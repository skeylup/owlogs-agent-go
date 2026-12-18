package owlogs

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// No test here reaches a real server: the rules and the ingest endpoint are
// httptest servers, and the waits between two fetches are returned, not slept.

func says(status int, body string, headers ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for i := 0; i+1 < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// scripted answers the requests one after the other, the last one for good,
// and remembers how it was asked.
type scripted struct {
	mu      sync.Mutex
	replies []http.HandlerFunc
	seen    []http.Header
	paths   []string
}

func newScripted(t *testing.T, replies ...http.HandlerFunc) (*scripted, *httptest.Server) {
	t.Helper()
	s := &scripted{replies: replies}
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)

	return s, server
}

func (s *scripted) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.seen = append(s.seen, r.Header.Clone())
	s.paths = append(s.paths, r.Method+" "+r.URL.Path)
	reply := s.replies[min(len(s.seen), len(s.replies))-1]
	s.mu.Unlock()
	reply(w, r)
}

func (s *scripted) requests() []http.Header {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]http.Header{}, s.seen...)
}

func sourceOf(t *testing.T, server *httptest.Server) *ruleSource {
	t.Helper()
	source := newRuleSource(server.URL+"/api/owlogs/rules", "secret-key")
	t.Cleanup(source.stop)

	return source
}

const oneRule = `{"rules":[{"target":"context","path":"user.email","action":"mask"}]}`

func TestTheRulesAreAskedWithTheKeyAndTheETagComesBack(t *testing.T) {
	script, server := newScripted(t,
		says(200, oneRule, "ETag", `"v1"`),
		says(304, ""),
		says(200, `{"rules":[{"target":"ip","action":"partial"},{"target":"uri","path":"token","action":"drop"}]}`, "ETag", "v2"),
		says(304, ""),
	)
	source := sourceOf(t, server)
	ctx := context.Background()

	if wait := source.fetch(ctx); wait != rulesRefresh {
		t.Errorf("wait after a success = %v", wait)
	}
	first := source.current.Load()
	if first == nil || len(first.rules) != 1 || first.rules[0].target != targetContext {
		t.Fatalf("rules = %+v", first)
	}

	if wait := source.fetch(ctx); wait != rulesRefresh {
		t.Errorf("wait after a 304 = %v", wait)
	}
	if source.current.Load() != first {
		t.Error("a 304 replaced the rules")
	}

	source.fetch(ctx)
	if second := source.current.Load(); second == first || len(second.rules) != 2 {
		t.Errorf("rules = %+v", second)
	}
	source.fetch(ctx)

	requests := script.requests()
	if len(requests) != 4 {
		t.Fatalf("%d requests", len(requests))
	}
	for _, header := range requests {
		if header.Get("X-Api-Key") != "secret-key" || header.Get("Accept") != "application/json" || header.Get("User-Agent") != "owlogs-agent-go/"+Version {
			t.Errorf("headers = %v", header)
		}
	}
	// What the server calls its version is sent back quoted, as a validator is.
	if got := []string{requests[0].Get("If-None-Match"), requests[1].Get("If-None-Match"), requests[2].Get("If-None-Match"), requests[3].Get("If-None-Match")}; strings.Join(got, "|") != `|"v1"|"v1"|"v2"` {
		t.Errorf("If-None-Match = %q", got)
	}
	if script.paths[0] != "GET /api/owlogs/rules" {
		t.Errorf("asked %q", script.paths[0])
	}
}

func TestARequestThatFailsKeepsTheRulesInPlace(t *testing.T) {
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	script, server := newScripted(t,
		says(200, oneRule, "ETag", `"v1"`),
		says(500, "boom"),
		says(503, "", "Retry-After", "1"),
		says(429, ""),
		says(302, "", "Location", "http://127.0.0.1:1/"),
		says(200, "not json"),
		says(200, `{"rules":`),
		says(200, ``),
		says(200, `{"workspace":"acme"}`),
		says(200, `{"rules":null}`),
		says(200, `[]`),
		says(200, `{"rules":{"target":"ip"}}`),
		says(200, `{"rules":[{"target":1}]}`),
		says(200, `{"rules":[{"target":"ip","action":"mask"}],"padding":"`+strings.Repeat("x", maxRulesBody)+`"}`),
		func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-hang:
			case <-r.Context().Done():
			}
		},
		says(200, oneRule),
	)
	source := sourceOf(t, server)
	source.timeout = 150 * time.Millisecond
	source.fetch(context.Background())
	kept := source.current.Load()
	if kept == nil {
		t.Fatal("the first fetch did not work")
	}

	for i := 1; i < len(script.replies)-1; i++ {
		started := time.Now()
		wait := source.fetch(context.Background())

		if source.current.Load() != kept {
			t.Fatalf("request %d replaced the rules in place", i+1)
		}
		if wait < rulesRetry || wait > rulesRetryMax {
			t.Errorf("request %d: wait = %v", i+1, wait)
		}
		if took := time.Since(started); took > 2*time.Second {
			t.Errorf("request %d took %v", i+1, took)
		}
	}
	// The ETag of the rules in place is still the one sent.
	if got := script.requests()[len(script.replies)-2].Get("If-None-Match"); got != `"v1"` {
		t.Errorf("If-None-Match = %q", got)
	}
	// And a good answer after all that is taken.
	source.fetch(context.Background())
	if source.current.Load() == kept {
		t.Error("the last, good answer was not taken")
	}
}

func TestAnAnswerWithoutRulesIsAWorkspaceWithoutRules(t *testing.T) {
	_, server := newScripted(t, says(200, oneRule), says(200, `{"rules":[]}`))
	source := sourceOf(t, server)

	source.fetch(context.Background())
	source.fetch(context.Background())

	if set := source.current.Load(); set == nil || !set.empty() {
		t.Errorf("rules = %+v", set)
	}
}

func TestRulesThatDoNotParseAreSkippedWhenFetched(t *testing.T) {
	_, server := newScripted(t, says(200, `{"rules":[
		{"target":"nowhere","path":"a","action":"mask"},
		{"target":"context","path":"a..b","action":"mask"},
		{"target":"context","action":"mask"},
		{"target":"context","path":"email","action":"hash"},
		{"target":"context","path":"email","action":"partial"},
		{"target":"ip","path":null,"action":"drop"}
	],"extra":"ignored"}`))
	source := sourceOf(t, server)

	source.fetch(context.Background())

	set := source.current.Load()
	if set == nil || len(set.rules) != 2 || set.rules[0].action != actionPartial || set.rules[1].target != targetIP {
		t.Errorf("rules = %+v", set)
	}
}

func TestTheWaitAfterFailuresGrowsFromAMinuteToTenAndStartsOver(t *testing.T) {
	_, server := newScripted(t, says(500, ""), says(500, ""), says(500, ""), says(500, ""), says(500, ""), says(500, ""),
		says(200, oneRule), says(500, ""))
	source := sourceOf(t, server)

	var waits []time.Duration
	for range 8 {
		waits = append(waits, source.fetch(context.Background()))
	}

	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute, rulesRefresh, time.Minute}
	for i := range want {
		if waits[i] != want[i] {
			t.Fatalf("waits = %v, want %v", waits, want)
		}
	}
}

func TestARefusedKeyOrAServerWithoutRulesIsAskedAgainInAnHour(t *testing.T) {
	for _, status := range []int{401, 403, 404, 410} {
		_, server := newScripted(t, says(200, oneRule), says(500, ""), says(status, "no"), says(500, ""))
		source := sourceOf(t, server)
		source.fetch(context.Background())
		kept := source.current.Load()
		source.fetch(context.Background())

		if wait := source.fetch(context.Background()); wait != time.Hour {
			t.Errorf("%d: wait = %v", status, wait)
		}
		if source.current.Load() != kept {
			t.Errorf("%d replaced the rules", status)
		}
		// It is not a failure to count: the next real one starts at a minute.
		if wait := source.fetch(context.Background()); wait != time.Minute {
			t.Errorf("%d: the failure after it waits %v", status, wait)
		}
	}
}

func TestAFetchThatPanicsIsAFailure(t *testing.T) {
	source := newRuleSource("http://127.0.0.1:1/rules", "k")
	source.client = nil

	if wait := source.attempt(); wait != time.Minute {
		t.Errorf("wait = %v", wait)
	}
	if source.current.Load() != nil {
		t.Error("rules appeared")
	}
}

func TestAnAddressThatCannotBeReachedIsAFailure(t *testing.T) {
	for _, address := range []string{"http://127.0.0.1:1/rules", "://nowhere", "http://[::1"} {
		source := newRuleSource(address, "k")
		source.timeout = time.Second

		if wait := source.fetch(context.Background()); wait != time.Minute {
			t.Errorf("%s: wait = %v", address, wait)
		}
	}
}

// What the loop does between the fetches: the waits are the outcome's, and the
// time is not slept.
func TestTheLoopAsksAgainAfterEachWait(t *testing.T) {
	for name, c := range map[string]struct {
		reply http.HandlerFunc
		wait  time.Duration
	}{
		"success":   {says(200, oneRule), rulesRefresh},
		"not found": {says(404, ""), time.Hour},
		"failure":   {says(500, ""), time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			script, server := newScripted(t, c.reply)
			source := sourceOf(t, server)
			var waits []time.Duration
			source.sleep = func(ctx context.Context, wait time.Duration) bool {
				waits = append(waits, wait)

				return len(waits) < 3 && ctx.Err() == nil
			}

			source.start()
			select {
			case <-source.done:
			case <-time.After(5 * time.Second):
				t.Fatal("the loop did not end")
			}

			if len(waits) != 3 || waits[0] != c.wait {
				t.Errorf("waits = %v", waits)
			}
			if len(script.requests()) != 3 {
				t.Errorf("%d requests", len(script.requests()))
			}
			select {
			case <-source.first:
			default:
				t.Error("the first attempt did not end")
			}
		})
	}
}

func TestStoppingEndsTheLoopAndTheRequestInFlight(t *testing.T) {
	arrived := make(chan struct{})
	_, server := newScripted(t, func(_ http.ResponseWriter, r *http.Request) {
		close(arrived)
		<-r.Context().Done()
	})
	source := sourceOf(t, server)
	source.start()
	<-arrived

	source.stop()

	select {
	case <-source.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop did not end")
	}
	// It does not start again, and waiting for it is over.
	source.start()
	source.waitFirst(context.Background())
}

func TestARuleSourceStoppedBeforeItStartedNeverAsks(t *testing.T) {
	script, server := newScripted(t, says(200, oneRule))
	source := sourceOf(t, server)

	source.stop()
	source.start()
	source.waitFirst(context.Background())

	select {
	case <-source.done:
	case <-time.After(5 * time.Second):
		t.Fatal("done is not closed")
	}
	if len(script.requests()) != 0 {
		t.Error("the rules were asked after the stop")
	}
	// Without rules at all, nothing is a no-op away.
	var none *ruleSource
	none.start()
	none.stop()
	none.waitFirst(context.Background())
}

func TestWaitsAreJitteredAndEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := time.Now()
	if !sleepWithJitter(ctx, 10*time.Millisecond) || time.Since(started) < 8*time.Millisecond {
		t.Error("the wait did not last")
	}
	cancel()
	if sleepWithJitter(ctx, time.Hour) {
		t.Error("a cancelled wait said it went on")
	}
}

func TestTheRulesUrlIsTheIngestUrlWithRules(t *testing.T) {
	for ingest, want := range map[string]string{
		"https://www.owlogs.com/api/owlogs/ingest":     "https://www.owlogs.com/api/owlogs/rules",
		"https://www.owlogs.com/api/owlogs/ingest/":    "https://www.owlogs.com/api/owlogs/rules",
		"http://127.0.0.1:8080/api/owlogs/ingest?x=1":  "http://127.0.0.1:8080/api/owlogs/rules?x=1",
		"https://owlogs.test/ingest":                   "https://owlogs.test/rules",
		"https://owlogs.test/ingest#top":               "https://owlogs.test/rules",
		"http://127.0.0.1:8080":                        "",
		"http://127.0.0.1:8080/api/owlogs/ingestion":   "",
		"http://127.0.0.1:8080/api/owlogs/ingest/more": "",
		"ftp://example.com/ingest":                     "",
		"://nowhere":                                   "",
		"/api/owlogs/ingest":                           "",
		"":                                             "",
	} {
		if got := rulesURLFrom(ingest); got != want {
			t.Errorf("rulesURLFrom(%q) = %q, want %q", ingest, got, want)
		}
	}
	for given, want := range map[string]string{
		"https://rules.example.com/x": "https://rules.example.com/x", "ftp://example.com/x": "", "x": "", "://nowhere": "",
	} {
		if got := validRulesURL(given); got != want {
			t.Errorf("validRulesURL(%q) = %q, want %q", given, got, want)
		}
	}
}

// ingestion is an ingest endpoint that keeps the rows it is sent, decoded.
type ingestion struct {
	*httptest.Server
	mu   sync.Mutex
	rows []map[string]any
}

func newIngestion(t *testing.T) *ingestion {
	t.Helper()
	i := &ingestion{}
	i.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		i.mu.Lock()
		i.rows = append(i.rows, batch.Logs...)
		i.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(i.Close)

	return i
}

func (i *ingestion) received() []map[string]any {
	i.mu.Lock()
	defer i.mu.Unlock()

	return append([]map[string]any{}, i.rows...)
}

func agentFor(t *testing.T, ingest *ingestion, rulesURL string) *agent {
	t.Helper()
	a := newAgent(settings{
		apiKey: "k", url: ingest.URL + "/api/owlogs/ingest", rulesURL: rulesURL,
		maxRows: 100, batchSize: 100, interval: time.Hour, timeout: 5 * time.Second,
	})
	t.Cleanup(a.close)

	return a
}

func loggedRow(message string) *row {
	return &row{
		Message: message, Level: 200, LevelName: "INFO", LoggedAt: "2026-12-18 10:00:00.000", Count: 1, Runtime: "go",
		URI: "GET /reset?email=ada%40example.com&step=2", IP: "203.0.113.24", UserAgent: "Mozilla/5.0", UserID: "42",
		Context: map[string]any{"user": map[string]any{"email": "ada@example.com", "id": 7.0}, "plan": "pro"},
	}
}

const shippedRules = `{"rules":[
	{"target":"context","path":"user.email","action":"mask"},
	{"target":"uri","path":"email","action":"drop"},
	{"target":"ip","path":null,"action":"partial"},
	{"target":"user_agent","path":null,"action":"drop"},
	{"target":"user_id","path":null,"action":"mask"}
]}`

func TestTheBatchThatIsShippedHasTheRulesApplied(t *testing.T) {
	ingest := newIngestion(t)
	_, server := newScripted(t, says(200, shippedRules, "ETag", `"v1"`))
	a := agentFor(t, ingest, server.URL+"/api/owlogs/rules")
	first, second := loggedRow("first"), loggedRow("second")
	a.push(first)
	a.push(second)

	// The background send waits for the first answer about the rules.
	a.flushInBackground()

	rows := ingest.received()
	if len(rows) != 2 {
		t.Fatalf("rows = %v", rows)
	}
	for _, sent := range rows {
		user := sent["context"].(map[string]any)["user"].(map[string]any)
		if user["email"] != "********" || user["id"] != 7.0 || sent["context"].(map[string]any)["plan"] != "pro" {
			t.Errorf("context = %v", sent["context"])
		}
		if sent["uri"] != "GET /reset?step=2" || sent["ip"] != "203.0.113.0" || sent["user_id"] != "********" {
			t.Errorf("uri %v ip %v user_id %v", sent["uri"], sent["ip"], sent["user_id"])
		}
		if _, kept := sent["user_agent"]; kept {
			t.Errorf("user_agent = %v", sent["user_agent"])
		}
		if sent["message"] == nil || sent["runtime"] != "go" {
			t.Errorf("row = %v", sent)
		}
	}
	// What was logged is what is buffered: the application's maps are not ours.
	if first.Context["user"].(map[string]any)["email"] != "ada@example.com" || first.IP != "203.0.113.24" || first.UserAgent != "Mozilla/5.0" {
		t.Errorf("the buffered row changed: %+v", first)
	}
}

func TestARowSentAgainAfterARefusalHasTheRulesAppliedOnce(t *testing.T) {
	ingest := newIngestion(t)
	_, server := newScripted(t, says(200, shippedRules))
	a := agentFor(t, ingest, server.URL+"/api/owlogs/rules")
	a.rules.start()
	a.rules.waitFirst(context.Background())
	a.push(loggedRow("again"))

	// A batch cut in halves is encoded twice: the second time reads the same row.
	batch, body, _ := a.take(false)
	a.requeue(batch)
	again, second, _ := a.take(false)

	if len(again) != 1 || string(second) != string(body) || !strings.Contains(string(body), `"user_id":"********"`) || !strings.Contains(string(body), `"ip":"203.0.113.0"`) {
		t.Errorf("first %s\nagain %s", body, second)
	}
	if strings.Contains(string(body), "ada@example.com") || strings.Contains(string(second), "ada@example.com") {
		t.Errorf("an email was sent: %s %s", body, second)
	}
}

// A row that the rules cannot read is not sent as it is: it is the only case
// where the rules cost a row, and the other rows go on.
func TestARowThatTheRulesCannotReadDoesNotHoldTheOthersBack(t *testing.T) {
	a := newAgent(settings{maxRows: 10, batchSize: 100, interval: time.Hour, timeout: time.Second})
	a.rules = newRuleSource("http://127.0.0.1:1/rules", "k")
	t.Cleanup(a.close)
	a.rules.current.Store(rulesOf(t, `[{"target":"context","path":"a","action":"mask"}]`))
	a.push(&row{Message: "unreadable", Context: map[string]any{"a": 1, "c": make(chan int)}})
	a.push(&row{Message: "sound", Context: map[string]any{"a": 1}})

	_, body, _ := a.take(false)

	if !strings.Contains(string(body), "sound") || strings.Contains(string(body), "unreadable") || len(a.rows) != 0 {
		t.Errorf("body = %s, %d rows left", body, len(a.rows))
	}
}

// The rules are asked in the background: the application's log calls and the
// flush at the end of a command never wait for a server that does not answer.
func TestLoggingNeverWaitsForTheRulesServer(t *testing.T) {
	ingest := newIngestion(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	arrived := make(chan struct{}, 10)
	_, server := newScripted(t, func(_ http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	a := agentFor(t, ingest, server.URL+"/api/owlogs/rules")
	a.rules.timeout = 10 * time.Second

	started := time.Now()
	for i := range 200 {
		a.push(loggedRow("row " + string(rune('a'+i%26))))
	}
	if took := time.Since(started); took > 500*time.Millisecond {
		t.Errorf("200 log calls took %v", took)
	}
	<-arrived

	started = time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a.flush(ctx, true)

	if took := time.Since(started); took > time.Second {
		t.Errorf("the final flush took %v", took)
	}
	// Identical rows merge: one row per letter.
	if rows := ingest.received(); len(rows) != 26 {
		t.Errorf("%d rows were sent", len(rows))
	}
}

// The first background send waits for the rules, no longer than twice their
// timeout: a server that never answers delays the first batch, not the logs.
func TestTheFirstBackgroundSendWaitsForTheRulesButNotForever(t *testing.T) {
	ingest := newIngestion(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	_, server := newScripted(t, func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	a := agentFor(t, ingest, server.URL+"/api/owlogs/rules")
	a.rules.timeout = 150 * time.Millisecond
	a.push(loggedRow("late"))

	started := time.Now()
	a.flushInBackground()

	if took := time.Since(started); took > 3*time.Second {
		t.Errorf("the send waited %v", took)
	}
	rows := ingest.received()
	if len(rows) != 1 {
		t.Fatalf("rows = %v", rows)
	}
	// No rules yet: the row goes as it was logged, the server hides what it must.
	if rows[0]["ip"] != "203.0.113.24" {
		t.Errorf("row = %v", rows[0])
	}
	// The next send does not wait again.
	a.push(loggedRow("next"))
	started = time.Now()
	a.flushInBackground()
	if took := time.Since(started); took > 100*time.Millisecond {
		t.Errorf("the next send waited %v", took)
	}
}

func TestAnAgentWithoutRulesSendsRowsAsLogged(t *testing.T) {
	ingest := newIngestion(t)
	a := agentFor(t, ingest, "")
	if a.rules != nil {
		t.Fatal("an agent without a rules URL has a rule source")
	}
	a.push(loggedRow("plain"))

	a.flushInBackground()

	rows := ingest.received()
	if len(rows) != 1 || rows[0]["ip"] != "203.0.113.24" || rows[0]["user_id"] != "42" {
		t.Errorf("rows = %v", rows)
	}
}
