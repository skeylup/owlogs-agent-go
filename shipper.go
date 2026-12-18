package owlogs

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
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
	// batchIDHeader names a batch: the server stores a batch sent twice once.
	batchIDHeader = "X-Owlogs-Batch-Id"
	batchIDBytes  = 16
)

// agent buffers rows in memory and sends them in the background.
type agent struct {
	// attempts holds the identifiers and units of work of the queued attempts.
	attempts attemptStore

	settings     settings
	redact       redactor
	client       *http.Client
	processTrace string
	// rules is the workspace's interception rules, fetched in the background
	// and applied to every row as it is encoded; nil when they are off.
	rules *ruleSource

	mu          sync.Mutex
	rows        []*row
	seen        map[string]*row
	dropped     int
	timer       *time.Timer
	pausedUntil time.Time
	kicked      bool
	// cancelSend stops the background request in flight.
	cancelSend context.CancelFunc
	// finals counts the final flushes waiting for their turn.
	finals int
	// sending lets one flush run at a time, so rows keep their order; a
	// channel, so that waiting for it ends with the context.
	sending chan struct{}
	// unsent is the last batch put back, sent again as it was (same body,
	// same id) while it still heads the buffer: the server may have stored
	// the first copy.
	unsent *unsentBatch
	// batchLimit caps the rows of the next batches after a 413.
	batchLimit int
}

type unsentBatch struct {
	rows []*row
	body []byte
	id   string
}

func newAgent(s settings) *agent {
	a := &agent{
		settings: s,
		redact:   newRedactor(s.redactBuiltin, s.redactKeys, s.redactValues),
		client: &http.Client{
			Timeout: s.timeout,
			// A redirect must not carry the API key elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		processTrace: newSpanID(),
		seen:         map[string]*row{},
		sending:      make(chan struct{}, 1),
		batchLimit:   maxBatchRows,
	}
	if s.rulesURL != "" {
		a.rules = newRuleSource(s.rulesURL, s.apiKey)
	}

	return a
}

// close ends what the agent does in the background on its own: the fetch of
// the rules. The rows already buffered are still sent.
func (a *agent) close() {
	a.rules.stop()
}

// push adds a row to the buffer. It never blocks on the network.
func (a *agent) push(out *row) {
	if rate, ok := a.settings.sampling[out.LevelName]; ok && rand.Float64() >= rate {
		return
	}
	out.fit()
	// The first row starts the fetch of the rules, in a goroutine of its own:
	// no log call waits for it, and a command that ends within a second
	// still has its rules when it sends.
	a.rules.start()

	a.mu.Lock()
	defer a.mu.Unlock()

	key := out.fingerprint()
	if first, ok := a.seen[key]; ok && !out.distinct {
		first.Count++
		first.FirstAt = first.LoggedAt
		first.LastAt = out.LoggedAt
		if len(out.Measures) > len(first.Measures) {
			first.Measures = out.Measures
		}

		return
	}
	a.rows = append(a.rows, out)
	if !out.distinct {
		a.seen[key] = out
	}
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
		// A dropped notice hands back what it was counting.
		a.dropped += max(a.rows[0].lost, 1)
		a.rows = a.rows[1:]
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
	// The first batch waits for the first answer about the rules, no more than
	// a few seconds: this goroutine is the agent's, not the application's. A
	// final flush never waits (it runs in the application's call).
	a.rules.start()
	a.rules.waitFirst(context.Background())
	a.flush(context.Background(), false)
}

// takeoverGrace is what a final flush leaves a send in flight to be answered:
// cancelling a batch the server has already stored would send it twice.
const takeoverGrace = time.Second

// acquire waits for the right to send. A final flush gives the send in flight
// takeoverGrace to end (half of what is left of ctx at most), then cancels it.
func (a *agent) acquire(ctx context.Context, final bool) bool {
	if final {
		a.mu.Lock()
		a.finals++
		a.mu.Unlock()
		defer func() {
			a.mu.Lock()
			a.finals--
			a.mu.Unlock()
		}()

		wait := takeoverGrace
		if deadline, ok := ctx.Deadline(); ok {
			wait = min(wait, time.Until(deadline)/2)
		}
		grace := time.NewTimer(wait)
		defer grace.Stop()
		select {
		case a.sending <- struct{}{}:
			return true
		case <-grace.C:
		case <-ctx.Done():
		}
		a.mu.Lock()
		if a.cancelSend != nil {
			a.cancelSend()
		}
		a.mu.Unlock()
	}
	select {
	case a.sending <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

// yielding tells a background flush that a final one waits for its turn.
func (a *agent) yielding() bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.finals > 0
}

// flush sends what is buffered when it starts; rows logged meanwhile wait for
// the next one. A final flush ends with ctx, takes over from a background one
// and ignores the pause: the rows are lost otherwise.
func (a *agent) flush(ctx context.Context, final bool) {
	if !a.acquire(ctx, final) {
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

	for remaining > 0 && ctx.Err() == nil && (final || !a.yielding()) {
		batch, body, id := a.take(final)
		if len(batch) == 0 {
			break
		}
		remaining -= len(batch)
		next, again := a.deliver(ctx, final, batch, body, id)
		if !next {
			return
		}
		remaining += again
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.rows) > 0 {
		a.scheduleLocked(a.settings.interval)
	}
}

// deliver sends one batch and tells whether to go on with the next one, and
// how many of its rows are back in the buffer to be sent in smaller batches.
func (a *agent) deliver(ctx context.Context, final bool, batch []*row, body []byte, id string) (bool, int) {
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

	answer, err := a.send(ctx, body, id)
	status := answer.status
	switch {
	case err != nil && errors.Is(ctx.Err(), context.Canceled):
		// The final flush took over: it sends these rows again.
		a.putBack(batch, body, id, 0, false)
	case err != nil || status >= 500 || status == http.StatusRequestTimeout:
		// Not stored for sure: the server's 503, or no connection at all.
		refused := status == http.StatusServiceUnavailable || neverSent(err)
		a.putBack(batch, body, id, cmp.Or(answer.retryAfter, retryPause), refused)
	case answer.code == "quota_exhausted" || answer.code == "subscription_required" ||
		status == http.StatusPaymentRequired || status == http.StatusForbidden:
		warn("the server refused the logs (%d %s): pausing", status, answer.code)
		a.putBack(batch, body, id, longPause, true)
	case status == http.StatusTooManyRequests:
		a.putBack(batch, body, id, cmp.Or(answer.retryAfter, rateLimitPause), true)
	case status == http.StatusRequestEntityTooLarge && len(batch) > 1:
		// Too large for the server: sent again in halves, down to one row.
		a.mu.Lock()
		a.batchLimit = len(batch) / 2
		a.mu.Unlock()
		a.requeue(batch)

		return true, len(batch)
	default:
		a.accepted(batch, status, answer)

		return true, 0
	}

	return false, 0
}

// accepted ends a batch the server answered for good.
func (a *agent) accepted(batch []*row, status int, answer answer) {
	a.mu.Lock()
	a.unsent = nil
	if status < 300 {
		a.batchLimit = maxBatchRows
	}
	a.mu.Unlock()
	switch {
	case status >= 300:
		warn("a batch of %d rows was refused (%d) and dropped", len(batch), status)
	case answer.rejected > 0:
		warn("the server set aside %d rows of a batch of %d", answer.rejected, len(batch))
	}
}

// take removes the next batch from the buffer and encodes it.
func (a *agent) take(final bool) ([]*row, []byte, string) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if !final && time.Now().Before(a.pausedUntil) {
		a.scheduleLocked(time.Until(a.pausedUntil))

		return nil, nil, ""
	}
	// Before the dropped-rows notice, which would change the batch.
	if unsent := a.unsent; unsent != nil {
		a.unsent = nil
		if heads(a.rows, unsent.rows) {
			a.rows = a.rows[len(unsent.rows):]
			for _, sent := range unsent.rows {
				sent.taken = true
			}

			return unsent.rows, unsent.body, unsent.id
		}
	}

	if a.dropped > 0 {
		number, name := 300, "WARNING"
		notice := &row{
			Message: fmt.Sprintf("owlogs.agent.dropped_rows: %d log rows were dropped client-side during an ingest outage", a.dropped),
			Level:   number, LevelName: name, LoggedAt: stamp(time.Now()), Count: 1,
			Channel: "owlogs", Origin: "internal", Runtime: "go",
			AppName: a.settings.appName, AppEnv: a.settings.appEnv,
			lost: a.dropped,
		}
		notice.fit()
		a.rows = append([]*row{notice}, a.rows...)
		a.dropped = 0
	}

	var encoded []json.RawMessage
	size, count := 0, 0
	for count < len(a.rows) && len(encoded) < max(a.batchLimit, 1) {
		data, err := a.encode(a.rows[count])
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
		sent.taken = true
	}
	if len(encoded) == 0 {
		return nil, nil, ""
	}
	body, err := json.Marshal(map[string]any{"logs": encoded})
	if err != nil {
		warn("a batch could not be encoded: %v", err)

		return nil, nil, ""
	}

	return batch, body, newBatchID()
}

// encode is a row as it leaves the application: the interception rules are
// applied to a copy, the buffered row stays as it was logged.
func (a *agent) encode(r *row) ([]byte, error) {
	sent, err := a.rules.sendable(r)
	if err != nil {
		return nil, err
	}

	return json.Marshal(sent)
}

// heads tells whether rows starts with exactly the rows of batch.
func heads(rows, batch []*row) bool {
	if len(batch) == 0 || len(rows) < len(batch) {
		return false
	}
	for index, sent := range batch {
		if rows[index] != sent {
			return false
		}
	}

	return true
}

// newBatchID names a batch. A batch sent again keeps its id (see unsent):
// the server stores it once. Random, so that two batches with the same rows
// (the same line twice in a millisecond) are both kept.
func newBatchID() string {
	bytes := make([]byte, batchIDBytes)
	// crypto/rand.Read never fails.
	_, _ = crand.Read(bytes)

	return hex.EncodeToString(bytes)
}

// answer is what the server said about a batch.
type answer struct {
	status     int
	code       string
	retryAfter time.Duration
	// rejected counts the rows of an accepted batch the server set aside.
	rejected int
}

func (a *agent) send(ctx context.Context, body []byte, id string) (answer, error) {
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
	req.Header.Set(batchIDHeader, id)

	res, err := a.client.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer res.Body.Close()
	var reply struct {
		Error    string            `json:"error"`
		Rejected []json.RawMessage `json:"rejected"`
	}
	// An accepted batch or a proxy page has no code.
	_ = json.NewDecoder(io.LimitReader(res.Body, maxPayload)).Decode(&reply)
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, maxPayload))

	return answer{res.StatusCode, reply.Error, retryAfter(res.Header.Get("Retry-After"), time.Now()), len(reply.Rejected)}, nil
}

// retryAfter reads a Retry-After in seconds or as an HTTP date, bounded by
// maxRetryAfter; 0 when absent or unreadable.
func retryAfter(header string, now time.Time) time.Duration {
	if header == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(header); err == nil {
		// Bounded before the multiplication, which would overflow.
		return time.Duration(min(max(seconds, 0), int(maxRetryAfter/time.Second))) * time.Second
	}
	at, err := http.ParseTime(header)
	if err != nil {
		return 0
	}

	return min(max(at.Sub(now), 0), maxRetryAfter).Round(time.Second)
}

// neverSent tells a request that failed before reaching the server.
func neverSent(err error) bool {
	failed, ok := errors.AsType[*net.OpError](err)

	return ok && failed.Op == "dial"
}

// putBack puts a batch back at the head of the buffer, to be sent again as it
// was after pause. The rows of a refused batch take measures again, which
// drops the body kept (see amend).
func (a *agent) putBack(batch []*row, body []byte, id string, pause time.Duration, refused bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pausedUntil = time.Now().Add(pause)
	a.unsent = &unsentBatch{rows: batch, body: body, id: id}
	for _, sent := range batch {
		// Once in doubt, a row stays so: a later refusal says nothing of the
		// first copy.
		sent.maybeStored = sent.maybeStored || !refused
		sent.taken = sent.maybeStored
	}
	a.rows = append(append([]*row{}, batch...), a.rows...)
	a.trimLocked()
	a.scheduleLocked(pause)
}

// requeue puts a batch back to be encoded again (a smaller batch).
func (a *agent) requeue(batch []*row) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.unsent = nil
	for _, sent := range batch {
		// The server refused it (413).
		sent.taken = sent.maybeStored
	}
	a.rows = append(append([]*row{}, batch...), a.rows...)
	a.trimLocked()
}

// warn writes to stderr, never through slog: the agent would ship its own line.
func warn(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "owlogs: "+format+"\n", args...)
}
