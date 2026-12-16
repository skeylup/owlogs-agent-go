package owlogs_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Only the end of a command sends.
const never = "600000"

// stderr catches what the agent warns about. Call it before the application
// boots, so that no goroutine of the agent runs while os.Stderr changes.
func stderr(t *testing.T) func() string {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Stderr
	os.Stderr = file
	t.Cleanup(func() {
		os.Stderr = previous
		file.Close()
	})

	return func() string {
		printed, err := os.ReadFile(file.Name())
		if err != nil {
			t.Fatal(err)
		}

		return string(printed)
	}
}

func reply(status int, body string, headers ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for i := 0; i+1 < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func messages(rows []map[string]any) []string {
	out := []string{}
	for _, row := range rows {
		message, _ := row["message"].(string)
		out = append(out, message)
	}

	return out
}

func distinct(rows []map[string]any) int {
	seen := map[string]bool{}
	for _, message := range messages(rows) {
		seen[message] = true
	}

	return len(seen)
}

func TestARefusedBatchIsDroppedWithAWarning(t *testing.T) {
	for _, status := range []int{401, 422} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			printed := stderr(t)
			fake := newFake(t)
			fake.status = []int{status}
			app := boot(t, fake, map[string]string{"OWLOGS_FLUSH_INTERVAL_MS": never}, &report{})
			app.Command("report:run").AssertSuccessful()
			app.Command("report:run").AssertSuccessful()

			// Sending the same batch again would be refused again.
			if rows := fake.received(); len(rows) != 2 {
				t.Errorf("rows = %v", messages(rows))
			}
			want := "owlogs: a batch of 2 rows was refused (" + strconv.Itoa(status) + ") and dropped"
			if !strings.Contains(printed(), want) {
				t.Errorf("stderr = %q", printed())
			}
			if strings.Contains(printed(), "test-key") {
				t.Errorf("the key was printed: %q", printed())
			}
		})
	}
}

func TestAnExhaustedPlanPausesAndKeepsTheRows(t *testing.T) {
	for name, refusal := range map[string]http.HandlerFunc{
		"quota":          reply(429, `{"error":"quota_exhausted"}`, "Retry-After", "1"),
		"subscription":   reply(400, `{"error":"subscription_required"}`),
		"payment":        reply(402, ""),
		"forbidden":      reply(403, "<html>a proxy page</html>"),
		"forbidden_json": reply(403, `{"error":12}`),
	} {
		t.Run(name, func(t *testing.T) {
			printed := stderr(t)
			fake := newFake(t)
			fake.replies = []http.HandlerFunc{refusal}
			ctx := boot(t, fake, map[string]string{"OWLOGS_BATCH_SIZE": "1"}, nil).Context()

			slog.InfoContext(ctx, "first")
			waitFor(t, "the warning", func() bool { return strings.Contains(printed(), "pausing") })
			slog.InfoContext(ctx, "second")
			// Longer than the flush interval and than Retry-After.
			time.Sleep(1200 * time.Millisecond)

			if requests := fake.requests(); len(requests) != 1 {
				t.Errorf("the pause was not held: %v", requests)
			}
		})
	}
}

func TestTheEndOfACommandSendsWhatAPauseHolds(t *testing.T) {
	stderr(t)
	fake := newFake(t)
	fake.replies = []http.HandlerFunc{reply(402, "")}
	app := boot(t, fake, map[string]string{"OWLOGS_FLUSH_INTERVAL_MS": never}, &report{})
	app.Command("report:run")
	app.Command("report:run")

	if rows := fake.received(); len(rows) != 4 {
		t.Errorf("rows = %v", messages(rows))
	}
}

func TestAPauseEndsWithTheDelayTheServerAsksFor(t *testing.T) {
	fake := newFake(t)
	fake.replies = []http.HandlerFunc{reply(429, "", "Retry-After", "1")}
	ctx := boot(t, fake, nil, nil).Context()
	started := time.Now()
	slog.InfoContext(ctx, "kept")

	fake.wait(t, "kept")
	if waited := time.Since(started); waited < 900*time.Millisecond {
		t.Errorf("sent again after %v", waited)
	}
}

// A delay that is negative, or too large for a time.Duration, must not turn
// into a loop of requests.
func TestAnAbsurdRetryAfterDoesNotHammerTheServer(t *testing.T) {
	for _, value := range []string{"-1", "10000000000", "99999999999999999999", "soon"} {
		t.Run(value, func(t *testing.T) {
			fake := newFake(t)
			for range 100 {
				fake.replies = append(fake.replies, reply(503, "", "Retry-After", value))
			}
			ctx := boot(t, fake, nil, nil).Context()
			slog.InfoContext(ctx, "kept")
			waitFor(t, "the first request", func() bool { return len(fake.requests()) > 0 })
			time.Sleep(300 * time.Millisecond)

			if requests := fake.requests(); len(requests) != 1 {
				t.Errorf("%d requests in 300 ms", len(requests))
			}
		})
	}
}

func TestRowsAreKeptWhenTheConnectionFails(t *testing.T) {
	for name, failure := range map[string]http.HandlerFunc{
		"connection_cut":  func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
		"request_timeout": reply(408, ""),
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFake(t)
			fake.replies = []http.HandlerFunc{failure}
			app := boot(t, fake, map[string]string{"OWLOGS_FLUSH_INTERVAL_MS": never}, &report{})
			app.Command("report:run").AssertSuccessful()
			app.Command("report:run").AssertSuccessful()

			// The kept rows go first, and repeats stay separate from them.
			want := "report started|report done|report started|report done"
			if got := strings.Join(messages(fake.received()), "|"); got != want {
				t.Errorf("received %q", got)
			}
		})
	}
}

func TestACommandEndsWhenTheServerIsDownOrHangs(t *testing.T) {
	t.Run("down", func(t *testing.T) {
		fake := newFake(t)
		fake.Close()
		app := boot(t, fake, nil, &report{})
		started := time.Now()
		app.Command("report:run").AssertSuccessful()

		if took := time.Since(started); took > 3*time.Second {
			t.Errorf("the command took %v", took)
		}
	})
	t.Run("hangs", func(t *testing.T) {
		release := make(chan struct{})
		fake := newFake(t)
		t.Cleanup(func() { close(release) })
		for range 10 {
			fake.replies = append(fake.replies, func(http.ResponseWriter, *http.Request) { <-release })
		}
		app := boot(t, fake, map[string]string{"OWLOGS_FLUSH_INTERVAL_MS": never, "OWLOGS_TIMEOUT": "1"}, &report{})
		started := time.Now()
		app.Command("report:run").AssertSuccessful()

		if took := time.Since(started); took < 900*time.Millisecond || took > 4*time.Second {
			t.Errorf("the command took %v with a timeout of 1 s", took)
		}
	})
}

func TestTheEndOfACommandTakesOverASendInFlight(t *testing.T) {
	var cancelled atomic.Bool
	arrived := make(chan struct{})
	fake := newFake(t)
	fake.replies = []http.HandlerFunc{func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(arrived)
		select {
		case <-r.Context().Done():
			cancelled.Store(true)
		case <-time.After(8 * time.Second):
		}
	}}
	app := boot(t, fake, map[string]string{"OWLOGS_BATCH_SIZE": "1", "OWLOGS_FLUSH_INTERVAL_MS": never}, &report{})
	slog.InfoContext(app.Context(), "in flight")
	<-arrived
	started := time.Now()
	app.Command("report:run").AssertSuccessful()

	if took := time.Since(started); took > 3*time.Second {
		t.Errorf("the command waited for the send: %v", took)
	}
	waitFor(t, "the cancellation", cancelled.Load)
	waitFor(t, "the three rows", func() bool { return len(fake.received()) == 3 })
	if got := messages(fake.received()); got[0] != "in flight" {
		t.Errorf("received %q", got)
	}
	// The cancelled send may have reached the server: its copy keeps its id.
	if first, again := fake.headers[0].Get("X-Owlogs-Batch-Id"), fake.headers[1].Get("X-Owlogs-Batch-Id"); first == "" || again != first {
		t.Errorf("ids %q then %q", first, again)
	}
}

func TestARedirectIsNotFollowed(t *testing.T) {
	var followed atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Add(1) }))
	t.Cleanup(other.Close)
	printed := stderr(t)
	fake := newFake(t)
	fake.replies = []http.HandlerFunc{reply(307, "", "Location", other.URL)}
	app := boot(t, fake, map[string]string{"OWLOGS_FLUSH_INTERVAL_MS": never}, &report{})
	app.Command("report:run")

	if followed.Load() != 0 {
		t.Error("the key followed a redirect")
	}
	if !strings.Contains(printed(), "refused (307)") {
		t.Errorf("stderr = %q", printed())
	}
}

func TestAnInvalidIngestURLDoesNotBreakTheApplication(t *testing.T) {
	for name, url := range map[string]string{"unparsable": "://nowhere", "scheme": "ftp://example.com/ingest"} {
		t.Run(name, func(t *testing.T) {
			fake := newFake(t)
			app := boot(t, fake, map[string]string{"OWLOGS_INGEST_URL": url}, &report{})

			app.Command("report:run").AssertSuccessful()
		})
	}
}

func TestAFullBufferDropsTheOldestRowsAndSaysHowMany(t *testing.T) {
	fake := newFake(t)
	// The server fails four times, with the buffer full each time.
	fake.status = []int{500, 500, 500, 500}
	app := boot(t, fake, map[string]string{
		"OWLOGS_BUFFER_MAX_ROWS": "5", "OWLOGS_FLUSH_INTERVAL_MS": never, "OWLOGS_BATCH_SIZE": "500",
		"APP_NAME": strings.Repeat("s", 200),
	}, &report{})
	ctx := app.Context()
	for i := range 12 {
		slog.InfoContext(ctx, "row "+strconv.Itoa(i))
	}
	// Each command logs two rows.
	for range 5 {
		app.Command("report:run")
	}

	// 12 rows and the 10 of the commands were logged: what was not delivered
	// is what the notices count.
	rows := fake.received()
	dropped, delivered := 0, 0
	for _, row := range rows {
		message, _ := row["message"].(string)
		rest, ok := strings.CutPrefix(message, "owlogs.agent.dropped_rows: ")
		if !ok {
			delivered += int(row["count"].(float64))

			continue
		}
		count, _, _ := strings.Cut(rest, " ")
		n, err := strconv.Atoi(count)
		if err != nil {
			t.Fatal(err)
		}
		dropped += n
		if name, _ := row["app_name"].(string); row["level_name"] != "WARNING" || row["channel"] != "owlogs" || len(name) != 128 {
			t.Errorf("notice = %v", row)
		}
	}
	if dropped+delivered != 22 || delivered > 7 {
		t.Errorf("%d delivered and %d counted as dropped of 22: %v", delivered, dropped, messages(rows))
	}
	if got := messages(rows); got[len(got)-1] != "report done" {
		t.Errorf("the newest row was dropped: %v", got)
	}
}

func TestBatchesHoldAtMostFiveHundredRows(t *testing.T) {
	fake := newFake(t)
	app := boot(t, fake, map[string]string{"OWLOGS_BATCH_SIZE": "100000", "OWLOGS_FLUSH_INTERVAL_MS": never}, &report{})
	ctx := app.Context()
	for i := range 1200 {
		slog.InfoContext(ctx, "row "+strconv.Itoa(i))
	}
	app.Command("report:run")

	// A send cut by the end of the command is sent again: count the distinct.
	waitFor(t, "all the rows", func() bool { return distinct(fake.received()) == 1202 })
	for _, size := range fake.requests() {
		if size > 500 {
			t.Errorf("a batch of %d rows", size)
		}
	}
}

func TestLargeRowsAreSplitIntoSmallBatches(t *testing.T) {
	fake := newFake(t)
	app := boot(t, fake, map[string]string{"OWLOGS_FLUSH_INTERVAL_MS": never}, &report{})
	ctx := app.Context()
	blob := strings.Repeat("x", 200<<10)
	for i := range 4 {
		slog.InfoContext(ctx, "large "+strconv.Itoa(i), "blob", blob)
	}
	// Larger than a whole batch: it still goes, alone.
	slog.InfoContext(ctx, "huge", "blob", strings.Repeat("x", 600<<10))
	app.Command("report:run")

	if got := fake.requests(); !slices.Equal(got, []int{2, 2, 1, 2}) {
		t.Errorf("batches = %v", got)
	}
}

func TestConcurrentLoggingLosesNothing(t *testing.T) {
	fake := newFake(t)
	app := boot(t, fake, map[string]string{"OWLOGS_BATCH_SIZE": "7", "OWLOGS_FLUSH_INTERVAL_MS": "10"}, &report{})
	ctx := app.Context()
	parent := slog.Default().With("worker_pool", "a").WithGroup("job")
	var group sync.WaitGroup
	for worker := range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			logger := parent.With("worker", worker)
			for i := range 50 {
				logger.InfoContext(ctx, strconv.Itoa(worker)+"/"+strconv.Itoa(i), "i", i)
			}
		}()
	}
	group.Wait()
	app.Command("report:run")

	waitFor(t, "all the rows", func() bool { return distinct(fake.received()) == 402 })
	for _, row := range fake.received() {
		message := row["message"].(string)
		worker, _, found := strings.Cut(message, "/")
		if !found {
			continue
		}
		job := row["context"].(map[string]any)["job"].(map[string]any)
		if strconv.Itoa(int(job["worker"].(float64))) != worker {
			t.Errorf("%s carries the attributes of another logger: %v", message, job)
		}
	}
}

func TestSamplingKeepsAShareOfALevel(t *testing.T) {
	fake := newFake(t)
	app := boot(t, fake, map[string]string{
		"OWLOGS_SAMPLE_INFO": "0", "OWLOGS_SAMPLE_WARNING": "1", "OWLOGS_SAMPLE_ERROR": "half",
		"OWLOGS_FLUSH_INTERVAL_MS": never,
	}, &report{})
	ctx := app.Context()
	for i := range 20 {
		slog.InfoContext(ctx, "info "+strconv.Itoa(i))
	}
	slog.WarnContext(ctx, "warning")
	slog.ErrorContext(ctx, "error")
	app.Command("report:run")

	if got := strings.Join(messages(fake.received()), "|"); got != "warning|error" {
		t.Errorf("received %q", got)
	}
}

func TestTheAgentStaysOffWhenDisabled(t *testing.T) {
	fake := newFake(t)
	app := boot(t, fake, map[string]string{"OWLOGS_ENABLED": "false"}, &report{})
	app.Command("report:run").AssertSuccessful()
	app.Get("/missing")

	if requests := fake.requests(); len(requests) != 0 {
		t.Errorf("requests = %v", requests)
	}
}

// Neither line ends a command, so nothing is sent before the interval.
func TestOtherDebugLinesSendNothing(t *testing.T) {
	fake := newFake(t)
	ctx := boot(t, fake, map[string]string{"OWLOGS_FLUSH_INTERVAL_MS": never, "OWLOGS_BATCH_SIZE": "500"}, nil).Context()
	slog.InfoContext(ctx, "buffered")
	slog.DebugContext(ctx, "command finished")
	slog.DebugContext(context.WithoutCancel(ctx), "something else", "exit_code", 0)

	if requests := fake.requests(); len(requests) != 0 {
		t.Errorf("requests = %v", requests)
	}
}

func TestACommandEndingDuringASlowSendDoesNotSendTheRowsTwice(t *testing.T) {
	fake := newFake(t)
	arrived := make(chan struct{})
	fake.replies = []http.HandlerFunc{func(w http.ResponseWriter, _ *http.Request) {
		close(arrived)
		time.Sleep(300 * time.Millisecond)
		w.WriteHeader(http.StatusAccepted)
	}}
	app := boot(t, fake, map[string]string{"OWLOGS_BATCH_SIZE": "1", "OWLOGS_FLUSH_INTERVAL_MS": never}, &report{})
	slog.InfoContext(app.Context(), "in flight")
	<-arrived
	app.Command("report:run").AssertSuccessful()

	if got := messages(fake.received()); len(got) != distinct(fake.received()) {
		t.Errorf("rows sent twice: %q", got)
	}
}
