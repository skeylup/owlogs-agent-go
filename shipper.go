package owlogs

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"
)

const (
	maxPayload     = 512 << 10
	retryPause     = 10 * time.Second
	rateLimitPause = time.Minute
	longPause      = 5 * time.Minute
	maxRetryAfter  = time.Hour
)

// agent buffers rows in memory and sends them in the background.
type agent struct {
	settings     settings
	redact       redactor
	client       *http.Client
	processTrace string

	mu          sync.Mutex
	rows        []*row
	seen        map[string]*row
	dropped     int
	timer       *time.Timer
	pausedUntil time.Time
	kicked      bool
	// cancelSend stops the background request in flight.
	cancelSend context.CancelFunc
	// sending lets one flush run at a time, so rows keep their order; a
	// channel, so that waiting for it ends with the context.
	sending chan struct{}
}

func newAgent(s settings) *agent {
	return &agent{
		settings: s,
		redact:   redactor(s.redactKeys),
		client: &http.Client{
			Timeout: s.timeout,
			// A redirect must not carry the API key elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		processTrace: newSpanID(),
		seen:         map[string]*row{},
		sending:      make(chan struct{}, 1),
	}
}

// push adds a row to the buffer. It never blocks on the network.
func (a *agent) push(out *row) {
	if rate, ok := a.settings.sampling[out.LevelName]; ok && rand.Float64() >= rate {
		return
	}
	out.fit()

	a.mu.Lock()
	defer a.mu.Unlock()

	key := out.fingerprint()
	if first, ok := a.seen[key]; ok {
		first.Count++
		first.FirstAt = first.LoggedAt
		first.LastAt = out.LoggedAt

		return
	}
	a.rows = append(a.rows, out)
	a.seen[key] = out
	a.trimLocked()

	switch {
	case time.Now().Before(a.pausedUntil):
		a.scheduleLocked(time.Until(a.pausedUntil))
	case len(a.rows) >= a.settings.batchSize && !a.kicked:
		a.kicked = true
		go a.flushInBackground()
	default:
		a.scheduleLocked(a.settings.interval)
	}
}

// trimLocked drops the oldest rows over the cap.
func (a *agent) trimLocked() {
	for len(a.rows) > a.settings.maxRows {
		delete(a.seen, a.rows[0].fingerprint())
		a.rows = a.rows[1:]
		a.dropped++
	}
}

func (a *agent) scheduleLocked(after time.Duration) {
	if a.timer == nil {
		a.timer = time.AfterFunc(after, func() {
			a.mu.Lock()
			a.timer = nil
			a.mu.Unlock()
			a.flushInBackground()
		})
	}
}

func (a *agent) flushInBackground() {
	a.flush(context.Background(), false)
}

// flush sends what is buffered when it starts; rows logged meanwhile wait for
// the next one. A final flush ends with ctx, takes over from a background one
// and ignores the pause: the rows are lost otherwise.
func (a *agent) flush(ctx context.Context, final bool) {
	if final {
		a.mu.Lock()
		if a.cancelSend != nil {
			a.cancelSend()
		}
		a.mu.Unlock()
	}
	select {
	case a.sending <- struct{}{}:
	case <-ctx.Done():
		return
	}
	defer func() { <-a.sending }()

	a.mu.Lock()
	a.kicked = false
	remaining := len(a.rows)
	if a.dropped > 0 {
		remaining++
	}
	a.mu.Unlock()

	for remaining > 0 && ctx.Err() == nil {
		batch, body := a.take(final)
		if len(batch) == 0 {
			break
		}
		remaining -= len(batch)
		if !a.deliver(ctx, final, batch, body) {
			return
		}
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.rows) > 0 {
		a.scheduleLocked(a.settings.interval)
	}
}

// deliver sends one batch and tells whether to go on with the next one.
func (a *agent) deliver(ctx context.Context, final bool, batch []*row, body []byte) bool {
	ctx, cancel := context.WithTimeout(ctx, a.settings.timeout)
	defer cancel()
	if !final {
		a.mu.Lock()
		a.cancelSend = cancel
		a.mu.Unlock()
		defer func() {
			a.mu.Lock()
			a.cancelSend = nil
			a.mu.Unlock()
		}()
	}

	answer, err := a.send(ctx, body)
	status := answer.status
	switch {
	case err != nil && errors.Is(ctx.Err(), context.Canceled):
		// The final flush took over: it sends these rows again.
		a.putBack(batch, 0)
	case err != nil || status >= 500 || status == http.StatusRequestTimeout:
		a.putBack(batch, cmp.Or(answer.retryAfter, retryPause))
	case answer.code == "quota_exhausted" || answer.code == "subscription_required" ||
		status == http.StatusPaymentRequired || status == http.StatusForbidden:
		warn("the server refused the logs (%d %s): pausing", status, answer.code)
		a.putBack(batch, longPause)
	case status == http.StatusTooManyRequests:
		a.putBack(batch, cmp.Or(answer.retryAfter, rateLimitPause))
	default:
		if status >= 300 {
			warn("a batch of %d rows was refused (%d) and dropped", len(batch), status)
		}

		return true
	}

	return false
}

// take removes the next batch from the buffer and encodes it.
func (a *agent) take(final bool) ([]*row, []byte) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if !final && time.Now().Before(a.pausedUntil) {
		a.scheduleLocked(time.Until(a.pausedUntil))

		return nil, nil
	}
	if a.dropped > 0 {
		number, name := 300, "WARNING"
		a.rows = append([]*row{{
			Message: fmt.Sprintf("owlogs.agent.dropped_rows: %d log rows were dropped client-side during an ingest outage", a.dropped),
			Level:   number, LevelName: name, LoggedAt: stamp(time.Now()), Count: 1,
			Channel: "owlogs", Origin: "internal", Runtime: "go",
			AppName: a.settings.appName, AppEnv: a.settings.appEnv,
		}}, a.rows...)
		a.dropped = 0
	}

	var encoded []json.RawMessage
	size, count := 0, 0
	for count < len(a.rows) && len(encoded) < maxBatchRows {
		data, err := json.Marshal(a.rows[count])
		if err != nil {
			warn("a row could not be encoded: %v", err)
			count++

			continue
		}
		if len(encoded) > 0 && size+len(data) > maxPayload {
			break
		}
		encoded = append(encoded, data)
		size += len(data)
		count++
	}
	batch := a.rows[:count:count]
	a.rows = a.rows[count:]
	for _, sent := range batch {
		delete(a.seen, sent.fingerprint())
	}
	if len(encoded) == 0 {
		return nil, nil
	}
	body, err := json.Marshal(map[string]any{"logs": encoded})
	if err != nil {
		warn("a batch could not be encoded: %v", err)

		return nil, nil
	}

	return batch, body
}

// answer is what the server said about a batch.
type answer struct {
	status     int
	code       string
	retryAfter time.Duration
}

func (a *agent) send(ctx context.Context, body []byte) (answer, error) {
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write(body); err != nil {
		return answer{}, err
	}
	if err := writer.Close(); err != nil {
		return answer{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.settings.url, &compressed)
	if err != nil {
		return answer{}, err
	}
	req.Header.Set("X-Api-Key", a.settings.apiKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("User-Agent", "owlogs-agent-go/"+Version)

	res, err := a.client.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer res.Body.Close()
	var refusal struct {
		Error string `json:"error"`
	}
	// An accepted batch or a proxy page has no code.
	_ = json.NewDecoder(io.LimitReader(res.Body, maxPayload)).Decode(&refusal)
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, maxPayload))

	seconds, _ := strconv.Atoi(res.Header.Get("Retry-After"))

	return answer{res.StatusCode, refusal.Error, min(time.Duration(seconds)*time.Second, maxRetryAfter)}, nil
}

func (a *agent) putBack(batch []*row, pause time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pausedUntil = time.Now().Add(pause)
	a.rows = append(append([]*row{}, batch...), a.rows...)
	a.trimLocked()
	a.scheduleLocked(pause)
}

// warn writes to stderr, never through slog: the agent would ship its own line.
func warn(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "owlogs: "+format+"\n", args...)
}
