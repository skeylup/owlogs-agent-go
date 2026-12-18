package owlogs_test

import (
	"compress/gzip"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeOwlogs is an ingest endpoint that keeps what it receives.
type fakeOwlogs struct {
	*httptest.Server
	mu      sync.Mutex
	rows    []map[string]any
	headers []http.Header
	// status answers the next requests, 202 once it is empty.
	status []int
	// replies take over the next requests, before status does.
	replies []http.HandlerFunc
	// batches holds the size of every batch received, accepted or not.
	batches []int
	// rulesReply answers the agent's GETs for the interception rules, 404
	// while it is nil; rulesSeen holds what each asked for.
	rulesReply http.HandlerFunc
	rulesSeen  []rulesRequest
}

// rulesRequest is one GET for the interception rules.
type rulesRequest struct {
	path   string
	header http.Header
}

func newFake(t *testing.T) *fakeOwlogs {
	t.Helper()
	f := &fakeOwlogs{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			f.serveRules(w, r)

			return
		}
		reader, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Error(err)

			return
		}
		var batch struct {
			Logs []map[string]any `json:"logs"`
		}
		if err := json.NewDecoder(reader).Decode(&batch); err != nil {
			t.Error(err)

			return
		}
		f.mu.Lock()
		f.headers = append(f.headers, r.Header.Clone())
		f.batches = append(f.batches, len(batch.Logs))
		if len(f.replies) > 0 {
			reply := f.replies[0]
			f.replies = f.replies[1:]
			// A reply may hang, so it runs without the lock.
			f.mu.Unlock()
			reply(w, r)

			return
		}
		defer f.mu.Unlock()
		if len(f.status) > 0 {
			w.WriteHeader(f.status[0])
			f.status = f.status[1:]

			return
		}
		f.rows = append(f.rows, batch.Logs...)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(f.Close)

	return f
}

func (f *fakeOwlogs) serveRules(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.rulesSeen = append(f.rulesSeen, rulesRequest{r.URL.Path, r.Header.Clone()})
	reply := f.rulesReply
	f.mu.Unlock()
	if reply == nil {
		w.WriteHeader(http.StatusNotFound)

		return
	}
	reply(w, r)
}

// rulesRequests are the GETs for the rules received so far.
func (f *fakeOwlogs) rulesRequests() []rulesRequest {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]rulesRequest{}, f.rulesSeen...)
}

// serveRulesWith answers the next GETs for the rules.
func (f *fakeOwlogs) serveRulesWith(reply http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rulesReply = reply
}

func (f *fakeOwlogs) received() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]map[string]any{}, f.rows...)
}

func (f *fakeOwlogs) requests() []int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]int{}, f.batches...)
}

// waitFor polls until done, for at most five seconds.
func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if done() {
			return
		}
	}
	t.Fatalf("still waiting for %s", what)
}

// wait returns the row whose message starts with prefix.
func (f *fakeOwlogs) wait(t *testing.T, prefix string) map[string]any {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		for _, row := range f.received() {
			if message, _ := row["message"].(string); strings.HasPrefix(message, prefix) {
				return row
			}
		}
	}
	t.Fatalf("no row starts with %q in %v", prefix, f.received())

	return nil
}
