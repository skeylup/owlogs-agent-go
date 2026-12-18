package owlogs

import (
	"context"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// rulesTimeout is how long the server has to answer the rules.
	rulesTimeout = 2 * time.Second
	// rulesRefresh is the wait between two fetches once one worked (or the
	// server said nothing changed).
	rulesRefresh = 10 * time.Minute
	// rulesDenied is the wait after the server refused (401, 403) or does not
	// know (404, 410) the rules: a key or a server that does not change in a
	// minute.
	rulesDenied = time.Hour
	// rulesRetry is the first wait after a failure; it doubles up to
	// rulesRetryMax.
	rulesRetry    = time.Minute
	rulesRetryMax = 10 * time.Minute
	// maxRulesBody bounds what the agent reads of an answer.
	maxRulesBody = 1 << 20
)

// ruleSource fetches the rules of the workspace in the background and holds
// the last good ones. Reading them is one atomic load: the application's
// goroutines never wait for a fetch, a lock or the network. Whatever goes
// wrong (a 500, a timeout, a body that is not the rules), the rules in place
// stay in place.
type ruleSource struct {
	url, key string
	client   *http.Client
	// The wait of each outcome, and how it is slept: fields so that tests need
	// not wait.
	timeout, refresh, denied, retry, retryMax time.Duration
	sleep                                     func(ctx context.Context, wait time.Duration) bool

	// current is swapped whole, never changed.
	current atomic.Pointer[ruleSet]

	// etag and failures belong to the fetching goroutine.
	etag     string
	failures int

	ctx    context.Context
	cancel context.CancelFunc
	// started and first make start and the end of the first attempt happen once.
	started, firstOnce sync.Once
	// first is closed when the first attempt has ended, whatever its outcome.
	first chan struct{}
	// done is closed when the loop has ended.
	done chan struct{}
}

func newRuleSource(rulesURL, key string) *ruleSource {
	s := &ruleSource{
		url: rulesURL, key: key,
		client: &http.Client{
			// A redirect must not carry the API key elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		timeout: rulesTimeout, refresh: rulesRefresh, denied: rulesDenied, retry: rulesRetry, retryMax: rulesRetryMax,
		sleep: sleepWithJitter,
		first: make(chan struct{}),
		done:  make(chan struct{}),
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())

	return s
}

// rulesURLFrom is where the rules of an ingest URL are: its trailing /ingest
// replaced by /rules. "" for an URL that does not end so (or is not http).
func rulesURLFrom(ingest string) string {
	parsed, err := url.Parse(ingest)
	if err != nil || !usableURL(parsed) {
		return ""
	}
	base, ok := strings.CutSuffix(strings.TrimRight(parsed.Path, "/"), "/ingest")
	if !ok {
		return ""
	}
	parsed.Path, parsed.RawPath, parsed.Fragment = base+"/rules", "", ""

	return parsed.String()
}

// validRulesURL is the URL given by OWLOGS_RULES_URL, "" when it cannot be one.
func validRulesURL(value string) string {
	if parsed, err := url.Parse(value); err != nil || !usableURL(parsed) {
		return ""
	}

	return value
}

func usableURL(parsed *url.URL) bool {
	return (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != ""
}

// start begins fetching, once. It only starts a goroutine: nothing waits.
func (s *ruleSource) start() {
	if s == nil {
		return
	}
	s.started.Do(func() { go s.run() })
}

// stop ends the loop and the request in flight, for good. It does not wait.
func (s *ruleSource) stop() {
	if s == nil {
		return
	}
	s.cancel()
	// Never started: nothing else will close them.
	s.started.Do(func() {
		s.markFirst()
		close(s.done)
	})
	s.client.CloseIdleConnections()
}

// waitFirst gives the first fetch the time to end, no more than its timeout
// twice, so that the first batch is not sent before the rules are known when
// the server answers. It is called by the goroutine that sends in the
// background, never by the application's.
func (s *ruleSource) waitFirst(ctx context.Context) {
	if s == nil {
		return
	}
	timer := time.NewTimer(2 * s.timeout)
	defer timer.Stop()
	select {
	case <-s.first:
	case <-s.ctx.Done():
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (s *ruleSource) markFirst() {
	s.firstOnce.Do(func() { close(s.first) })
}

func (s *ruleSource) run() {
	defer close(s.done)
	for s.ctx.Err() == nil {
		wait := s.attempt()
		s.markFirst()
		if !s.sleep(s.ctx, wait) {
			return
		}
	}
	s.markFirst()
}

// attempt is one fetch that cannot panic the application.
func (s *ruleSource) attempt() (wait time.Duration) {
	defer func() {
		if recover() != nil {
			wait = s.failed()
		}
	}()

	return s.fetch(s.ctx)
}

// fetch asks the server for the rules once and says how long to wait before
// the next time.
func (s *ruleSource) fetch(ctx context.Context) time.Duration {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url, nil)
	if err != nil {
		return s.failed()
	}
	req.Header.Set("X-Api-Key", s.key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "owlogs-agent-go/"+Version)
	if s.etag != "" {
		req.Header.Set("If-None-Match", quoteETag(s.etag))
	}
	res, err := s.client.Do(req)
	if err != nil {
		return s.failed()
	}
	defer func() {
		// Read to the end, so that the connection is kept for the next time.
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, maxRulesBody))
		res.Body.Close()
	}()

	switch res.StatusCode {
	case http.StatusOK:
		body, err := io.ReadAll(io.LimitReader(res.Body, maxRulesBody+1))
		if err != nil || len(body) > maxRulesBody {
			return s.failed()
		}
		set, ok := parseRules(body)
		if !ok {
			return s.failed()
		}
		s.current.Store(set)
		s.etag = strings.TrimSpace(res.Header.Get("ETag"))
		s.failures = 0

		return s.refresh
	case http.StatusNotModified:
		s.failures = 0

		return s.refresh
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusGone:
		// Not a moment's trouble: the key is wrong, or the server does not have
		// rules (an older one). The rules in place stay.
		s.failures = 0

		return s.denied
	default:
		return s.failed()
	}
}

// failed counts a failure and gives the wait before trying again: a minute,
// doubling up to ten.
func (s *ruleSource) failed() time.Duration {
	s.failures++
	wait := s.retry
	for range s.failures - 1 {
		if wait >= s.retryMax {
			break
		}
		wait *= 2
	}

	return min(wait, s.retryMax)
}

// parseRules reads {"rules":[{"target","path","action"},...]}. False for
// anything else (not JSON, no list of rules): the rules in place stay, where an
// empty list would be a workspace that has none. A rule that does not parse is
// skipped, the others are kept.
func parseRules(body []byte) (*ruleSet, bool) {
	var document struct {
		Rules *[]wireRule `json:"rules"`
	}
	if err := json.Unmarshal(body, &document); err != nil || document.Rules == nil {
		return nil, false
	}
	set, _ := newRuleSet(*document.Rules)

	return set, true
}

// quoteETag is the ETag as If-None-Match sends it back: quoted.
func quoteETag(etag string) string {
	if strings.HasPrefix(etag, `"`) || strings.HasPrefix(etag, `W/"`) {
		return etag
	}

	return `"` + etag + `"`
}

// sleepWithJitter waits, 10% more or less, so that the processes of a fleet
// that started together do not all ask at the same second. False when ctx ended.
func sleepWithJitter(ctx context.Context, wait time.Duration) bool {
	if spread := int64(wait / 5); spread > 0 {
		wait += time.Duration(rand.Int64N(spread+1)) - wait/10
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// sendable is the row as it must be sent, with the rules in place applied.
func (s *ruleSource) sendable(r *row) (any, error) {
	if s == nil {
		return r, nil
	}

	return s.current.Load().sendable(r)
}
