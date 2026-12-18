package owlogs_test

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"go.laravel.com/event"
	"go.laravel.com/httpclient"
	"go.laravel.com/queue"
)

// send logs with the application booted and returns what reached the server,
// without the two rows of the command that sends.
func send(t *testing.T, env map[string]string, log func(ctx context.Context)) []map[string]any {
	t.Helper()
	fake := newFake(t)
	vars := map[string]string{"OWLOGS_FLUSH_INTERVAL_MS": never, "OWLOGS_BATCH_SIZE": "500"}
	for name, value := range env {
		vars[name] = value
	}
	app := boot(t, fake, vars, &report{})
	log(app.Context())
	app.Command("report:run")
	out := []map[string]any{}
	for _, row := range fake.received() {
		switch row["message"] {
		// "command finished" is only sent when debug rows are.
		case "report started", "report done", "command finished":
		default:
			out = append(out, row)
		}
	}

	return out
}

func TestEachSlogLevelBecomesAServerLevel(t *testing.T) {
	rows := send(t, map[string]string{"OWLOGS_LEVEL": "debug"}, func(ctx context.Context) {
		for _, level := range []slog.Level{
			slog.LevelDebug - 4, slog.LevelDebug, slog.LevelInfo, slog.LevelInfo + 2,
			slog.LevelWarn, slog.LevelError, slog.LevelError + 4,
		} {
			slog.Log(ctx, level, level.String())
		}
	})

	got := []string{}
	for _, row := range rows {
		got = append(got, row["level_name"].(string)+":"+strconv.Itoa(int(row["level"].(float64))))
	}
	// Below debug is under the lowest level the agent reads.
	want := "DEBUG:100 INFO:200 NOTICE:250 WARNING:300 ERROR:400 CRITICAL:500"
	if strings.Join(got, " ") != want {
		t.Errorf("levels = %v", got)
	}
}

func TestTheLowestLevelSentIsConfigurable(t *testing.T) {
	for name, want := range map[string]string{
		"verbose": "INFO NOTICE WARNING ERROR CRITICAL",
		"info":    "INFO NOTICE WARNING ERROR CRITICAL",
		"notice":  "NOTICE WARNING ERROR CRITICAL", " Warn ": "WARNING ERROR CRITICAL",
		"warning": "WARNING ERROR CRITICAL", "error": "ERROR CRITICAL",
		"critical": "CRITICAL", "alert": "CRITICAL", "emergency": "CRITICAL",
	} {
		t.Run(name, func(t *testing.T) {
			rows := send(t, map[string]string{"OWLOGS_LEVEL": name}, func(ctx context.Context) {
				for _, level := range []slog.Level{
					slog.LevelDebug, slog.LevelInfo, slog.LevelInfo + 2, slog.LevelWarn, slog.LevelError, slog.LevelError + 4,
				} {
					slog.Log(ctx, level, level.String())
				}
			})

			got := []string{}
			for _, row := range rows {
				got = append(got, row["level_name"].(string))
			}
			if strings.Join(got, " ") != want {
				t.Errorf("levels = %v, want %s", got, want)
			}
		})
	}
}

type orderID uint64

type order struct {
	ID     int64
	APIKey string `json:"api_key"`
}

type panicking struct{}

func (panicking) MarshalJSON() ([]byte, error) { panic("no") }

type refusing struct{}

func (refusing) MarshalJSON() ([]byte, error) { return nil, errors.New("no") }

type account struct{ password string }

func (a account) LogValue() slog.Value {
	return slog.GroupValue(slog.String("password", a.password), slog.String("name", "Ada"))
}

func TestUnusualValuesAreSentSafely(t *testing.T) {
	rows := send(t, nil, func(ctx context.Context) {
		slog.InfoContext(ctx, "values",
			"elapsed", 1500*time.Millisecond,
			"at", time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("x", 3600)),
			"channel", make(chan int), "function", func() {},
			"panics", panicking{}, "refuses", refusing{}, "nothing", nil,
			"order", order{ID: 4, APIKey: "sk_live"},
			"sessions", []map[string]any{{"token": "t0ken", "id": 1}},
			"account", account{"hunter2"},
			slog.Group("password", "value", "hunter2"),
			slog.Group("", "inlined", true),
			slog.Group("empty"),
			slog.String("", "nameless"),
			"twice", "a scalar", slog.Group("twice", "then", "a group"),
		)
	})

	got := rows[0]["context"].(map[string]any)
	for key, want := range map[string]any{
		"elapsed": "1.5s", "at": "2026-01-02T02:04:05Z", "channel": "chan int", "function": "func()",
		"panics": "owlogs_test.panicking", "refuses": "owlogs_test.refusing",
		"nothing": nil, "password": "********", "inlined": true,
	} {
		if got[key] != want {
			t.Errorf("%s = %v, want %v", key, got[key], want)
		}
	}
	session := got["sessions"].([]any)[0].(map[string]any)
	person := got["account"].(map[string]any)
	if session["token"] != "********" || person["password"] != "********" || person["name"] != "Ada" {
		t.Errorf("sessions %v account %v", session, person)
	}
	if got["order"].(map[string]any)["api_key"] != "********" || got["twice"].(map[string]any)["then"] != "a group" {
		t.Errorf("context = %v", got)
	}
	if _, ok := got[""]; ok {
		t.Errorf("a nameless value was sent: %v", got)
	}
}

func TestTheUserIDMayBeAnyNumberOrText(t *testing.T) {
	for want, id := range map[string]any{
		"7": 7, "8": int32(8), "9": uint(9), "18446744073709551615": uint64(18446744073709551615),
		"2.5": 2.5, "u-1": "u-1", "42": orderID(42),
		// Beyond what a float64 holds exactly.
		"9007199254740993": orderID(9007199254740993),
	} {
		t.Run(want, func(t *testing.T) {
			rows := send(t, nil, func(ctx context.Context) { slog.InfoContext(ctx, "hello", "user_id", id) })

			if rows[0]["user_id"] != want {
				t.Errorf("user_id = %v", rows[0]["user_id"])
			}
		})
	}
}

func TestATraceIDAttributeSetsTheColumnAndAStackNeverStays(t *testing.T) {
	rows := send(t, nil, func(ctx context.Context) {
		slog.InfoContext(ctx, "traced", "trace_id", strings.Repeat("a", 40), "stack", "not a stack")
		slog.InfoContext(ctx, "numbered", "trace_id", 12)
	})

	if rows[0]["trace_id"] != strings.Repeat("a", 26) || rows[0]["context"] != nil {
		t.Errorf("row = %v", rows[0])
	}
	if rows[1]["context"].(map[string]any)["trace_id"] != float64(12) {
		t.Errorf("row = %v", rows[1])
	}
}

func TestMessagesAreCutBetweenCharactersAndNeverEmpty(t *testing.T) {
	rows := send(t, nil, func(ctx context.Context) {
		slog.InfoContext(ctx, "x"+strings.Repeat("é", 10_000))
		slog.InfoContext(ctx, "")
		record := slog.NewRecord(time.Time{}, slog.LevelInfo, "undated", 0)
		if err := slog.Default().Handler().Handle(ctx, record); err != nil {
			t.Error(err)
		}
	})

	long := rows[0]["message"].(string)
	if len(long) != 16<<10-1 || !utf8.ValidString(long) || strings.ContainsRune(long, utf8.RuneError) {
		t.Errorf("%d bytes", len(long))
	}
	if rows[1]["message"] != "(empty message)" {
		t.Errorf("message = %v", rows[1]["message"])
	}
	at, err := time.Parse("2006-01-02 15:04:05.000", rows[2]["logged_at"].(string))
	if err != nil || time.Since(at).Abs() > time.Minute || rows[2]["caller_file"] != nil {
		t.Errorf("row = %v, %v", rows[2], err)
	}
}

func TestAnErrorWithoutAStackGetsOne(t *testing.T) {
	rows := send(t, nil, func(ctx context.Context) {
		slog.ErrorContext(ctx, "payment failed", "error", errors.New("card declined"))
		slog.ErrorContext(ctx, "nothing to trace")
	})

	trace, _ := rows[0]["stacktrace"].(string)
	if !strings.HasPrefix(trace, "error: payment failed\nin values_test.go:") ||
		!strings.Contains(trace, "\nCaused by: card declined\n") || !strings.Contains(trace, "\n#0 ") {
		t.Errorf("stacktrace = %q", trace)
	}
	if rows[1]["stacktrace"] != nil {
		t.Errorf("stacktrace = %v", rows[1]["stacktrace"])
	}
}

func TestTheRedactedKeysAreConfigurable(t *testing.T) {
	// OWLOGS_REDACT_KEYS adds to the built-in lists.
	rows := send(t, map[string]string{"OWLOGS_REDACT_KEYS": " Internal , ,note_to_self"}, func(ctx context.Context) {
		slog.InfoContext(ctx, "custom", "internal_ref", "x", "noteToSelf", "y", "password", "hidden", "shipping", "shown")
	})

	got := rows[0]["context"].(map[string]any)
	if got["internal_ref"] != "********" || got["noteToSelf"] != "********" || got["password"] != "********" || got["shipping"] != "shown" {
		t.Errorf("context = %v", got)
	}
}

func TestRedactionHidesPaymentIdentityAndOneTimeCodes(t *testing.T) {
	type customer struct {
		Name       string `json:"name"`
		PMType     string `json:"pm_type"`
		PMLastFour string `json:"pm_last_four"`
		StripeID   string `json:"stripe_id"`
	}
	rows := send(t, nil, func(ctx context.Context) {
		slog.InfoContext(ctx, "stripe.webhook",
			"payload", map[string]any{"data": map[string]any{"object": map[string]any{
				"payment_method_details": map[string]any{"card": map[string]any{"last4": "4242"}},
				"billing_details":        map[string]any{"email": "a@b.c"},
				"receipt_email":          "a@b.c",
				"shipping":               "express",
			}}},
			"user", customer{Name: "Ada", PMType: "visa", PMLastFour: "4242", StripeID: "cus_1"},
			"otp", "123456",
			"note", "client paid with 4242 4242 4242 4242 yesterday",
		)
	})

	got := rows[0]["context"].(map[string]any)
	object := got["payload"].(map[string]any)["data"].(map[string]any)["object"].(map[string]any)
	for _, key := range []string{"payment_method_details", "billing_details", "receipt_email"} {
		if object[key] != "********" {
			t.Errorf("%s = %v", key, object[key])
		}
	}
	if object["shipping"] != "express" {
		t.Errorf("shipping = %v", object["shipping"])
	}
	user := got["user"].(map[string]any)
	if user["name"] != "Ada" || user["pm_type"] != "********" || user["pm_last_four"] != "********" || user["stripe_id"] != "********" {
		t.Errorf("user = %v", user)
	}
	if got["otp"] != "********" || got["note"] != "client paid with ******** yesterday" {
		t.Errorf("context = %v", got)
	}
}

func TestRedactionCanBeTurnedOffPartly(t *testing.T) {
	log := func(ctx context.Context) {
		slog.InfoContext(ctx, "custom", "password", "a", "internal_ref", "b", "note", "card 4242 4242 4242 4242")
	}

	rows := send(t, map[string]string{"OWLOGS_REDACT_BUILTIN": "false", "OWLOGS_REDACT_KEYS": "internal"}, log)
	got := rows[0]["context"].(map[string]any)
	if got["password"] != "a" || got["internal_ref"] != "********" || got["note"] != "card ********" {
		t.Errorf("builtin off: context = %v", got)
	}

	rows = send(t, map[string]string{"OWLOGS_REDACT_VALUES": "false"}, log)
	got = rows[0]["context"].(map[string]any)
	if got["password"] != "********" || got["note"] != "card 4242 4242 4242 4242" {
		t.Errorf("values off: context = %v", got)
	}
}

func TestSlowQueriesFollowTheThreshold(t *testing.T) {
	long := "select '" + strings.Repeat("a", 600) + "'"
	queries := func(ctx context.Context) {
		slog.DebugContext(ctx, "query", "sql", long, "duration_ms", 200.0)
		slog.DebugContext(ctx, "query", "sql", "without a duration")
		slog.DebugContext(ctx, "query", "sql", "a duration in text", "duration_ms", "900")
	}

	rows := send(t, map[string]string{"OWLOGS_SLOW_QUERY_MS": "100"}, queries)
	if len(rows) != 1 || rows[0]["duration_ms"] != float64(200) {
		t.Fatalf("rows = %v", rows)
	}
	if sql := rows[0]["context"].(map[string]any)["sql"].(string); len(sql) != 500 {
		t.Errorf("sql is %d bytes", len(sql))
	}
	if message := rows[0]["message"].(string); message != "db.slow_query: 200ms — "+long[:100] {
		t.Errorf("message = %q", message)
	}

	for name, env := range map[string]map[string]string{
		"off":             {"OWLOGS_SLOW_QUERY_MS": "0"},
		"under":           {},
		"above_the_level": {"OWLOGS_SLOW_QUERY_MS": "100", "OWLOGS_LEVEL": "error"},
	} {
		t.Run(name, func(t *testing.T) {
			if rows := send(t, env, queries); len(rows) != 0 {
				t.Errorf("rows = %v", rows)
			}
		})
	}
}

// The lines come from the framework's own HTTP client.
func TestAFailedCallOfTheHTTPClientIsLoggedWithoutItsSecrets(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/broken" {
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	t.Cleanup(api.Close)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := listener.Addr().String()
	listener.Close()
	calls := func(ctx context.Context) {
		for _, url := range []string{
			"http://admin:s3cret@" + strings.TrimPrefix(api.URL, "http://") + "/broken?api_key=s3cret",
			api.URL + "/fine",
			"http://" + closed + "/gone?api_key=s3cret",
		} {
			_, _ = httpclient.Get(ctx, url)
		}
	}

	rows := send(t, nil, calls)
	got := []string{}
	for _, row := range rows {
		got = append(got, row["message"].(string))
		if row["level_name"] != "ERROR" {
			t.Errorf("row = %v", row)
		}
	}
	want := "http.error: 502 GET " + api.URL + "/broken|http.connection_failed: GET http://" + closed + "/gone"
	if strings.Join(got, "|") != want {
		t.Errorf("received %q", got)
	}

	if rows := send(t, map[string]string{"OWLOGS_AUTO_HTTP_CLIENT": "false"}, calls); len(rows) != 0 {
		t.Errorf("rows = %v", rows)
	}
}

func TestOnlySucceededAndFailedJobsAreLogged(t *testing.T) {
	job := queue.JobInfo{ID: "1", Name: "ChargeOrder", Connection: "redis", Queue: "default", Attempt: 1}
	dispatch := func(outcome queue.Outcome) func(context.Context) {
		return func(ctx context.Context) {
			if err := event.Dispatch(ctx, queue.JobProcessed{Job: job, Outcome: outcome}); err != nil {
				t.Error(err)
			}
			if err := event.Dispatch(ctx, queue.JobFailed{Job: job}); err != nil {
				t.Error(err)
			}
		}
	}

	// Any outcome but success is left to the other events.
	rows := send(t, nil, dispatch(queue.Released))
	if len(rows) != 1 || rows[0]["message"] != "job.failed: ChargeOrder" {
		t.Errorf("rows = %v", rows)
	}
	if rows := send(t, map[string]string{"OWLOGS_AUTO_JOBS": "false"}, dispatch(queue.Succeeded)); len(rows) != 0 {
		t.Errorf("rows = %v", rows)
	}
}
