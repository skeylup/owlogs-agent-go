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
}

func newFake(t *testing.T) *fakeOwlogs {
	t.Helper()
	f := &fakeOwlogs{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		defer f.mu.Unlock()
		f.headers = append(f.headers, r.Header.Clone())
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

func (f *fakeOwlogs) received() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]map[string]any{}, f.rows...)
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
