package owlogs_test

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	owlogs "github.com/skeylup/owlogs-agent-go"

	"go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/event"
	"go.laravel.com/laraveltest"
	"go.laravel.com/log"
	"go.laravel.com/queue"
	"go.laravel.com/routing"
	"go.laravel.com/validation"
	"go.laravel.com/web"
)

// hog keeps what /hog allocates, as a leak would.
var hog [][]byte

type report struct{ fail bool }

func (report) Name() string        { return "report:run" }
func (report) Description() string { return "Runs a report" }

func (r *report) Run(ctx context.Context, _ *console.Console) error {
	slog.InfoContext(ctx, "report started")
	slog.InfoContext(ctx, "report done", "rows", 3)
	if r.fail {
		return errors.New("the report broke")
	}

	return nil
}

type chargeOrder struct{}

func (chargeOrder) Handle(ctx context.Context) error {
	slog.InfoContext(ctx, "charging the order", "order", 42)

	return nil
}

func routes(route *routing.Router, _ *config.Config) {
	route.Get("/orders/{order}", func(r *web.Request) *web.Response {
		ctx := log.With(r.Context(), "tenant", "acme")
		slog.InfoContext(ctx, "showing the order",
			"order", 42, "api_token", "tok_live_123", slog.Group("invoice", "cvc_secret", "999", "brand", "visa"),
			"payload", struct{ Password, Name string }{"hunter2", "Ada"})

		return web.Text("ok")
	}).Name("orders.show")
	route.Get("/missing", func(*web.Request) *web.Response { return web.Abort(404) })
	route.Get("/boom", func(*web.Request) *web.Response { panic("kaboom") })
	route.Get("/hog", func(*web.Request) *web.Response {
		hog = append(hog, make([]byte, 64<<20))

		return web.Text("ok")
	}).Name("hog")
	route.Post("/signup", func(*web.Request) *web.Response {
		var invalid validation.Errors
		invalid.Add("email", "The email field is required.")
		invalid.Add("email", "The email must be valid.")
		invalid.Add("email", "A third message is not kept.")
		invalid.Add("password", "hunter2 is too short.")
		invalid.Add("name", strings.Repeat("é", 300))

		return web.InvalidErrors(invalid)
	}).Name("signup")
}

func boot(t *testing.T, fake *fakeOwlogs, env map[string]string, command *report) *laraveltest.Client {
	t.Helper()
	vars := map[string]string{
		"OWLOGS_API_KEY": "test-key", "OWLOGS_INGEST_URL": fake.URL,
		"OWLOGS_FLUSH_INTERVAL_MS": "20", "APP_NAME": "shop",
	}
	for name, value := range env {
		vars[name] = value
	}
	options := laravel.Options{Packages: []laravel.Package{owlogs.New()}, Routes: laravel.Routes{Web: routes}, Jobs: []any{chargeOrder{}}}
	// App.Run makes the application's logger the default one, which slog's
	// package functions write to; a test has to do it itself.
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	options.LogHandler = func(next slog.Handler, _ *config.Env) (slog.Handler, error) {
		slog.SetDefault(slog.New(next))

		return next, nil
	}
	if command != nil {
		options.Commands = []laravel.Command{command}
	}

	return laraveltest.New(t, options, laraveltest.Env(vars))
}

func TestARequestLogCarriesTheRequestAndHidesSecrets(t *testing.T) {
	fake := newFake(t)
	boot(t, fake, nil, nil).Get("/orders/42?page=2&access_token=abc").AssertOK()

	row := fake.wait(t, "showing the order")
	for column, want := range map[string]any{
		"origin": "http", "http_method": "GET", "uri": "GET /orders/42?page=2&access_token=********",
		"route_name": "orders.show", "route_action": "/orders/{order}", "app_name": "shop",
		"level_name": "INFO", "level": float64(200), "runtime": "go",
	} {
		if row[column] != want {
			t.Errorf("%s = %v, want %v", column, row[column], want)
		}
	}
	for _, column := range []string{"trace_id", "span_id", "ip", "logged_at"} {
		if row[column] == nil {
			t.Errorf("%s is missing", column)
		}
	}
	if file, _ := row["caller_file"].(string); file != "laravel_test.go" {
		t.Errorf("caller_file = %q", file)
	}
	context := row["context"].(map[string]any)
	invoice := context["invoice"].(map[string]any)
	payload := context["payload"].(map[string]any)
	if context["api_token"] != "********" || invoice["cvc_secret"] != "********" || payload["Password"] != "********" {
		t.Errorf("a secret was sent: %v", context)
	}
	if context["tenant"] != "acme" || invoice["brand"] != "visa" || payload["Name"] != "Ada" {
		t.Errorf("context is incomplete: %v", context)
	}
}

func TestAFailedResponseIsLogged(t *testing.T) {
	fake := newFake(t)
	boot(t, fake, nil, nil).Get("/missing").AssertNotFound()

	row := fake.wait(t, "http.response: 404 GET /missing")
	if row["level_name"] != "WARNING" || row["origin"] != "http" {
		t.Errorf("row = %v", row)
	}
}

func TestIgnoredPathsAreNotLoggedAsResponses(t *testing.T) {
	fake := newFake(t)
	app := boot(t, fake, map[string]string{"OWLOGS_IGNORED_PATHS": "missing"}, nil)
	app.Get("/missing")
	app.Get("/orders/1")
	fake.wait(t, "showing the order")

	for _, row := range fake.received() {
		if strings.HasPrefix(row["message"].(string), "http.response") {
			t.Errorf("unexpected row %v", row["message"])
		}
	}
}

func TestAPanicIsShippedWithItsStack(t *testing.T) {
	fake := newFake(t)
	boot(t, fake, nil, nil).Get("/boom").AssertStatus(500)

	row := fake.wait(t, "panic: kaboom")
	trace, _ := row["stacktrace"].(string)
	if row["level_name"] != "ERROR" || !strings.Contains(trace, "laravel_test.go") {
		t.Errorf("level %v, stacktrace %q", row["level_name"], trace)
	}
	if strings.Contains(trace, "/Users/") || strings.Contains(trace, "/home/") {
		t.Errorf("the stacktrace shows a path of the machine: %s", trace)
	}
	if row["caller_file"] != "laravel_test.go" || row["origin"] != "http" || row["uri"] != "GET /boom" {
		t.Errorf("caller %v origin %v uri %v", row["caller_file"], row["origin"], row["uri"])
	}
	fake.wait(t, "http.response: 500 GET /boom")
}

// A long interval: only the end of the command can send these rows.
func TestACommandSendsItsLogsBeforeItExits(t *testing.T) {
	fake := newFake(t)
	app := boot(t, fake, map[string]string{"OWLOGS_FLUSH_INTERVAL_MS": "600000"}, &report{})
	app.Command("report:run").AssertSuccessful()

	messages := []string{}
	for _, row := range fake.received() {
		messages = append(messages, row["message"].(string))
		if row["origin"] != "cli" {
			t.Errorf("origin = %v", row["origin"])
		}
	}
	if strings.Join(messages, "|") != "report started|report done" {
		t.Errorf("received %q", messages)
	}
}

func TestAFailingCommandSendsItsErrorBeforeItExits(t *testing.T) {
	fake := newFake(t)
	app := boot(t, fake, map[string]string{"OWLOGS_FLUSH_INTERVAL_MS": "600000"}, &report{fail: true})
	app.Command("report:run")

	for _, row := range fake.received() {
		if row["message"] == "the report broke" && row["level_name"] == "ERROR" {
			return
		}
	}
	t.Errorf("the error was not sent: %v", fake.received())
}

func TestAJobLogCarriesTheJob(t *testing.T) {
	fake := newFake(t)
	boot(t, fake, nil, nil).Attempt(chargeOrder{}).AssertSucceeded()

	row := fake.wait(t, "charging the order")
	if row["origin"] != "queue" || row["job_class"] == nil || row["job_attempt"] != float64(1) || row["trace_id"] == nil {
		t.Errorf("row = %v", row)
	}
}

func TestFinishedAndFailedJobsAreLogged(t *testing.T) {
	fake := newFake(t)
	ctx := boot(t, fake, nil, nil).Context()
	job := queue.JobInfo{ID: "1", Name: "ChargeOrder", Connection: "redis", Queue: "default", Attempt: 2}

	if err := event.Dispatch(ctx, queue.JobProcessed{Job: job, Outcome: queue.Succeeded, Duration: 30 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	if err := event.Dispatch(ctx, queue.JobFailed{Job: job, Err: errors.New("card declined")}); err != nil {
		t.Fatal(err)
	}

	dispatched := log.WithHidden(log.WithHidden(ctx, "owlogs.trace", "trace-of-the-request"), "owlogs.span", "span-of-the-request")
	other := queue.JobInfo{ID: "2", Name: "SendReceipt", Connection: "redis", Queue: "default", Attempt: 1}
	if err := event.Dispatch(dispatched, queue.JobProcessed{Job: other, Outcome: queue.Succeeded}); err != nil {
		t.Fatal(err)
	}
	linked := fake.wait(t, "job.completed: SendReceipt")
	if linked["trace_id"] != "trace-of-the-request" || linked["parent_span_id"] != "span-of-the-request" {
		t.Errorf("linked = %v", linked)
	}
	done := fake.wait(t, "job.completed: ChargeOrder")
	if done["trace_id"] != "1" {
		t.Errorf("trace_id = %v", done["trace_id"])
	}
	failed := fake.wait(t, "job.failed: ChargeOrder — card declined")
	if done["duration_ms"] != float64(30) || done["queue_name"] != "default" || failed["level_name"] != "ERROR" {
		t.Errorf("done %v failed %v", done, failed)
	}
}

func TestSlowQueriesAndFailedOutgoingCallsAreLogged(t *testing.T) {
	fake := newFake(t)
	ctx := boot(t, fake, nil, nil).Context()

	slog.DebugContext(ctx, "query", "sql", "select * from orders", "duration_ms", 900.0)
	slog.DebugContext(ctx, "query", "sql", "select 1", "duration_ms", 2.0)
	slog.DebugContext(ctx, "GET https://api.example.com/rates?key=abc 503", "status", 503, "duration_ms", 12.0)

	slow := fake.wait(t, "db.slow_query: 900ms — select * from orders")
	failed := fake.wait(t, "http.error: 503 GET https://api.example.com/rates")
	if slow["level_name"] != "WARNING" || failed["message"] != "http.error: 503 GET https://api.example.com/rates" {
		t.Errorf("slow %v failed %v", slow, failed)
	}
	if len(fake.received()) != 2 {
		t.Errorf("debug lines were sent: %v", fake.received())
	}
}

func TestRepeatedRowsAreCounted(t *testing.T) {
	fake := newFake(t)
	ctx := boot(t, fake, map[string]string{"OWLOGS_FLUSH_INTERVAL_MS": "200"}, nil).Context()
	for range 5 {
		slog.WarnContext(ctx, "disk almost full")
	}

	if row := fake.wait(t, "disk almost full"); row["count"] != float64(5) || row["last_at"] == nil {
		t.Errorf("row = %v", row)
	}
}

func TestRowsAreKeptWhenTheServerFailsAndSentLater(t *testing.T) {
	fake := newFake(t)
	fake.status = []int{500}
	app := boot(t, fake, map[string]string{"OWLOGS_FLUSH_INTERVAL_MS": "600000"}, &report{})
	app.Command("report:run")
	app.Command("report:run")

	// The first end of command meets the 500; the second sends what was kept
	// with its own rows.
	if rows := fake.received(); len(rows) != 4 {
		t.Errorf("rows = %v", rows)
	}
	headers := fake.headers[0]
	if headers.Get("X-Api-Key") != "test-key" || headers.Get("Content-Encoding") != "gzip" {
		t.Errorf("headers = %v", headers)
	}
}

func TestWithoutAKeyNothingIsSent(t *testing.T) {
	fake := newFake(t)
	app := boot(t, fake, map[string]string{"OWLOGS_API_KEY": ""}, &report{})
	app.Command("report:run").AssertSuccessful()

	if rows := fake.received(); len(rows) != 0 {
		t.Errorf("rows = %v", rows)
	}
}

type brokenError struct{ reason string }

func (e *brokenError) Error() string { return e.reason }

func TestAValueThatPanicsOrCannotBeEncodedDoesNotLoseTheRow(t *testing.T) {
	fake := newFake(t)
	ctx := boot(t, fake, nil, nil).Context()
	var broken *brokenError

	slog.ErrorContext(ctx, "odd values", "error", broken, "ratio", math.NaN())

	context := fake.wait(t, "odd values")["context"].(map[string]any)
	if context["ratio"] != "NaN" || context["error"] == nil {
		t.Errorf("context = %v", context)
	}
}

func TestARateLimitKeepsTheRowsAndDoesNotPauseForLong(t *testing.T) {
	fake := newFake(t)
	fake.status = []int{429}
	app := boot(t, fake, map[string]string{"OWLOGS_FLUSH_INTERVAL_MS": "600000"}, &report{})
	app.Command("report:run")
	app.Command("report:run")

	if rows := fake.received(); len(rows) != 4 {
		t.Errorf("rows = %v", rows)
	}
}

func TestNoRowIsLostOrSentTwiceUnderSteadyLogging(t *testing.T) {
	fake := newFake(t)
	app := boot(t, fake, map[string]string{"OWLOGS_BATCH_SIZE": "10", "OWLOGS_FLUSH_INTERVAL_MS": "20"}, &report{})
	ctx := app.Context()
	for i := range 500 {
		slog.InfoContext(ctx, "row "+strconv.Itoa(i))
	}

	for deadline := time.Now().Add(5 * time.Second); len(fake.received()) < 500 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	seen := map[any]bool{}
	for _, row := range fake.received() {
		seen[row["message"]] = true
	}
	if len(fake.received()) != 500 || len(seen) != 500 {
		t.Errorf("received %d rows, %d distinct", len(fake.received()), len(seen))
	}
}
