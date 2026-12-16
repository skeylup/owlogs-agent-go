package owlogs_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.laravel.com/event"
	"go.laravel.com/queue"
)

func TestABatchTooLargeForTheServerIsSentAgainInHalves(t *testing.T) {
	fake := newFake(t)
	fake.status = []int{http.StatusRequestEntityTooLarge}
	boot(t, fake, map[string]string{"OWLOGS_FLUSH_INTERVAL_MS": never}, &report{}).Command("report:run").AssertSuccessful()

	if got := fake.requests(); len(got) != 3 || got[0] != 2 || got[1] != 1 || got[2] != 1 {
		t.Errorf("batches = %v", got)
	}
	if rows := fake.received(); len(rows) != 2 {
		t.Errorf("rows = %v", messages(rows))
	}
}

func TestARowTooLargeOnItsOwnIsDroppedWithAWarning(t *testing.T) {
	printed := stderr(t)
	fake := newFake(t)
	fake.status = []int{413, 413, 413}
	boot(t, fake, map[string]string{"OWLOGS_FLUSH_INTERVAL_MS": never}, &report{}).Command("report:run").AssertSuccessful()

	if got := fake.requests(); len(got) != 3 {
		t.Errorf("batches = %v", got)
	}
	if !strings.Contains(printed(), "a batch of 1 rows was refused (413) and dropped") {
		t.Errorf("stderr = %q", printed())
	}
}

var batchIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

func TestABatchSentAgainKeepsItsID(t *testing.T) {
	fake := newFake(t)
	fake.status = []int{http.StatusInternalServerError}
	app := boot(t, fake, map[string]string{"OWLOGS_FLUSH_INTERVAL_MS": never}, &report{})
	app.Command("report:run")
	app.Command("report:run")

	first, again := fake.headers[0].Get("X-Owlogs-Batch-Id"), fake.headers[1].Get("X-Owlogs-Batch-Id")
	if !batchIDPattern.MatchString(first) || again != first {
		t.Errorf("ids %q then %q", first, again)
	}
	if next := fake.headers[len(fake.headers)-1].Get("X-Owlogs-Batch-Id"); next == first || len(fake.received()) != 4 {
		t.Errorf("the next batch has id %q, %d rows received", next, len(fake.received()))
	}
}

func TestRowsTheServerSetsAsideAreReported(t *testing.T) {
	printed := stderr(t)
	fake := newFake(t)
	fake.replies = []http.HandlerFunc{reply(202, `{"accepted":1,"rejected":[{"index":1,"field":"logged_at","message":"bad"}]}`)}
	boot(t, fake, map[string]string{"OWLOGS_FLUSH_INTERVAL_MS": never}, &report{}).Command("report:run").AssertSuccessful()

	if !strings.Contains(printed(), "the server set aside 1 rows of a batch of 2") {
		t.Errorf("stderr = %q", printed())
	}
}

func TestARetryAfterGivenAsADateIsHonoured(t *testing.T) {
	fake := newFake(t)
	at := time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)
	fake.replies = []http.HandlerFunc{reply(503, "", "Retry-After", at)}
	app := boot(t, fake, map[string]string{"OWLOGS_BATCH_SIZE": "1", "OWLOGS_FLUSH_INTERVAL_MS": "20"}, nil)
	ctx := app.Context()

	slog.InfoContext(ctx, "first")
	waitFor(t, "the refused batch", func() bool { return len(fake.requests()) == 1 })
	slog.InfoContext(ctx, "second")
	time.Sleep(300 * time.Millisecond)

	if got := fake.requests(); len(got) != 1 {
		t.Errorf("the pause was not kept: batches = %v", got)
	}
}

func TestAReleasedOrTimedOutJobIsLogged(t *testing.T) {
	fake := newFake(t)
	ctx := boot(t, fake, nil, nil).Context()
	job := queue.JobInfo{ID: "7", Name: "ChargeOrder", Connection: "redis", Queue: "payments", Attempt: 2}

	dispatch(t, ctx, queue.JobProcessed{Job: job, Outcome: queue.Retrying, Duration: 40 * time.Millisecond})
	dispatch(t, ctx, queue.JobProcessed{Job: job, Outcome: queue.Released})
	dispatch(t, ctx, queue.JobFailed{Job: job, Err: errors.Join(errors.New("stopped"), &queue.TimeoutError{Timeout: time.Minute})})

	released := fake.wait(t, "job.released_after_exception: ChargeOrder")
	context := released["context"].(map[string]any)
	if released["level_name"] != "WARNING" || context["attempt"] != float64(2) || context["queue"] != "payments" {
		t.Errorf("released = %v", released)
	}
	timedOut := fake.wait(t, "job.timed_out: ChargeOrder")
	if timedOut["level_name"] != "ERROR" || timedOut["context"].(map[string]any)["timeout_ms"] != float64(60000) {
		t.Errorf("timed out = %v", timedOut)
	}
	fake.wait(t, "job.failed: ChargeOrder")
	if rows := withPrefix(fake, "job.released_after_exception:"); len(rows) != 1 {
		t.Errorf("a job released on purpose was logged: %v", messages(rows))
	}
}

func TestJobReleasesAndTimeoutsCanBeTurnedOff(t *testing.T) {
	fake := newFake(t)
	ctx := boot(t, fake, map[string]string{"OWLOGS_AUTO_JOB_RELEASED_AFTER_EXCEPTION": "false", "OWLOGS_AUTO_JOB_TIMED_OUT": "false"}, nil).Context()
	job := queue.JobInfo{ID: "7", Name: "ChargeOrder"}

	dispatch(t, ctx, queue.JobProcessed{Job: job, Outcome: queue.Retrying})
	dispatch(t, ctx, queue.JobFailed{Job: job, Err: &queue.TimeoutError{Timeout: time.Second}})

	fake.wait(t, "job.failed: ChargeOrder")
	if rows := append(withPrefix(fake, "job.released"), withPrefix(fake, "job.timed_out")...); len(rows) != 0 {
		t.Errorf("rows = %v", messages(rows))
	}
}

func TestARequestThatKeepsMemoryLogsALeakSignal(t *testing.T) {
	fake := newFake(t)
	app := boot(t, fake, map[string]string{"OWLOGS_MEMORY_TRACKING": "true", "OWLOGS_LEAK_THRESHOLD_MB": "8"}, nil)
	// Garbage of earlier tests collected during the request would hide the growth.
	runtime.GC()
	app.Get("/hog?page=2&access_token=abc").AssertOK()

	row := fake.wait(t, "[octane.req.leak_signal]")
	context := row["context"].(map[string]any)
	if row["level_name"] != "WARNING" || context["delta_mb"].(float64) < 8 || context["route_name"] != "hog" || context["method"] != "GET" ||
		context["uri"] != "/hog?page=2&access_token=********" {
		t.Errorf("row = %v", row)
	}
}

func TestMemoryIsNotTrackedByDefault(t *testing.T) {
	fake := newFake(t)
	app := boot(t, fake, map[string]string{"OWLOGS_LEAK_THRESHOLD_MB": "1"}, nil)
	app.Get("/hog").AssertOK()
	app.Get("/missing")
	fake.wait(t, "http.response: 404")

	if rows := withPrefix(fake, "[octane.req.leak_signal]"); len(rows) != 0 {
		t.Errorf("rows = %v", messages(rows))
	}
}

func dispatch[T any](t *testing.T, ctx context.Context, value T) {
	t.Helper()
	if err := event.Dispatch(ctx, value); err != nil {
		t.Fatal(err)
	}
}
