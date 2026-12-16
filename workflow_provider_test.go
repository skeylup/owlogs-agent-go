package owlogs_test

// With TracerProvider, a command, a task or a job needs no call to Trace.

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	owlogs "github.com/skeylup/owlogs-agent-go"

	"go.laravel.com/console"
	"go.laravel.com/event"
	"go.laravel.com/queue"
	"go.laravel.com/schedule"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

const pkgPath = "github.com/skeylup/owlogs-agent-go_test."

type orderImported struct {
	Reference string
	APIToken  string
}

type plainStep struct{}

func (plainStep) Handle(ctx context.Context) error {
	slog.InfoContext(ctx, "inside plain job")
	// A job that logs nothing still stands between its dispatcher and the
	// job it dispatches.
	_, err := queue.Dispatch(ctx, silentStep{})

	return err
}

type silentStep struct{}

func (silentStep) Handle(ctx context.Context) error {
	_, err := queue.Dispatch(ctx, nestedStep{})

	return err
}

type failingStep struct{}

func (failingStep) Handle(context.Context) error { return errors.New("no stock") }

type restock struct{}

func (restock) Name() string        { return "stock:restock" }
func (restock) Description() string { return "Restocks" }

func (restock) Run(ctx context.Context, _ *console.Console) error {
	slog.InfoContext(ctx, "restocking")
	if err := event.Dispatch(ctx, orderImported{Reference: "A-1", APIToken: "hidden"}); err != nil {
		return err
	}
	if err := queue.DispatchSync(ctx, syncStep{}); err != nil {
		return err
	}
	_ = queue.DispatchSync(ctx, failingStep{})
	_, err := queue.Dispatch(ctx, plainStep{})

	return err
}

func TestWithTracerProviderNothingCallsTrace(t *testing.T) {
	fake := newFake(t)
	t.Setenv("OWLOGS_AUTO_EVENT_DISPATCH", "true")
	app := bootWorkflow(t, fake, owlogs.TracerProvider(nil))
	app.Command("stock:restock").AssertSuccessful()
	app.Command("queue:work --stop-when-empty --sleep=0").AssertSuccessful()

	rows := waitRows(t, fake,
		"restocking", "event.dispatched: orderImported", "inside sync job", "inside plain job", "inside nested job",
		"job.started: "+pkgPath+"syncStep", "job.completed: "+pkgPath+"syncStep",
		"job.failed: "+pkgPath+"failingStep — no stock",
		"job.started: "+pkgPath+"plainStep", "job.completed: "+pkgPath+"plainStep",
		"job.started: "+pkgPath+"silentStep", "job.completed: "+pkgPath+"silentStep",
		"job.started: "+pkgPath+"nestedStep")
	command := rows["restocking"]
	if command["origin"] != "cli" || command["span_id"] == nil || command["parent_span_id"] != nil {
		t.Errorf("command = %v", command)
	}
	for message, row := range rows {
		if row["trace_id"] != command["trace_id"] {
			t.Errorf("%s is in another workflow: %v", message, row)
		}
	}
	for _, message := range []string{"inside sync job", "inside plain job"} {
		if rows[message]["parent_span_id"] != command["span_id"] {
			t.Errorf("%s = %v", message, rows[message])
		}
	}
	// Each step hangs under the one that dispatched it, the silent one too.
	chain := []string{"job.started: " + pkgPath + "plainStep", "job.started: " + pkgPath + "silentStep", "job.started: " + pkgPath + "nestedStep"}
	for i := 1; i < len(chain); i++ {
		if rows[chain[i]]["parent_span_id"] != rows[chain[i-1]]["span_id"] {
			t.Errorf("%s = %v, under %v", chain[i], rows[chain[i]], rows[chain[i-1]])
		}
	}
	// The rows about one attempt share its span.
	for _, job := range []string{"syncStep", "plainStep", "silentStep"} {
		started, completed := rows["job.started: "+pkgPath+""+job], rows["job.completed: "+pkgPath+""+job]
		if started["span_id"] != completed["span_id"] || started["origin"] != "queue" || completed["origin"] != "queue" {
			t.Errorf("%s: %v and %v", job, started, completed)
		}
	}
	if rows["inside plain job"]["span_id"] != rows["job.started: "+pkgPath+"plainStep"]["span_id"] {
		t.Errorf("job = %v", rows["inside plain job"])
	}
	context := rows["event.dispatched: orderImported"]["context"].(map[string]any)
	data := context["data"].(map[string]any)
	if context["event_short"] != "orderImported" || data["Reference"] != "A-1" || data["APIToken"] != "********" {
		t.Errorf("event = %v", context)
	}
}

func TestARequestWithTracerProvider(t *testing.T) {
	fake := newFake(t)
	app := bootWorkflow(t, fake, owlogs.TracerProvider(nil))
	app.Get("/orders").AssertOK()
	app.Command("queue:work --stop-when-empty --sleep=0").AssertSuccessful()

	rows := waitRows(t, fake,
		"route.matched: GET /orders", "before", "end of request", "inside sync job", "inside queued job",
		"inside nested job", "job.started: "+pkgPath+"queuedStep")
	request := rows["before"]
	for message, row := range rows {
		if row["trace_id"] != request["trace_id"] {
			t.Errorf("%s is in another workflow: %v", message, row)
		}
	}
	for _, message := range []string{"route.matched: GET /orders", "end of request"} {
		if rows[message]["span_id"] != request["span_id"] {
			t.Errorf("%s = %v", message, rows[message])
		}
	}
	queued, nested := rows["inside queued job"], rows["inside nested job"]
	if rows["inside sync job"]["parent_span_id"] != request["span_id"] || queued["parent_span_id"] != request["span_id"] {
		t.Errorf("sync %v queued %v", rows["inside sync job"], queued)
	}
	if nested["parent_span_id"] != queued["span_id"] || rows["job.started: "+pkgPath+"queuedStep"]["span_id"] != queued["span_id"] {
		t.Errorf("nested %v queued %v", nested, queued)
	}
	report := fake.wait(t, "the job gave up")
	if report["trace_id"] != request["trace_id"] || report["origin"] != "queue" || report["parent_span_id"] != request["span_id"] {
		t.Errorf("report = %v", report)
	}
}

// An application that exports traces keeps its provider, wrapped.
func TestTracerProviderKeepsTheApplicationsProvider(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	exported := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	fake := newFake(t)
	app := bootWorkflow(t, fake, owlogs.TracerProvider(exported))
	app.Command("stock:import").AssertSuccessful()
	app.Command("queue:work --stop-when-empty --sleep=0").AssertSuccessful()

	rows := waitRows(t, fake, "importing the stock", "inside nested job")
	command, job := rows["importing the stock"], rows["inside nested job"]
	if job["trace_id"] != command["trace_id"] || job["parent_span_id"] != command["span_id"] {
		t.Errorf("command %v job %v", command, job)
	}
	spans := recorder.Ended()
	if len(spans) == 0 || !strings.HasPrefix(spans[0].SpanContext().TraceID().String(), command["trace_id"].(string)) {
		t.Errorf("exported %d spans", len(spans))
	}
}

// With the framework's own export and no TracerProvider, a command and its
// jobs still share their trace.
func TestAnExportingApplicationGroupsACommandAndItsJobs(t *testing.T) {
	fake := newFake(t)
	app := bootWorkflow(t, fake, sdktrace.NewTracerProvider())
	app.Command("stock:restock").AssertSuccessful()
	app.Command("queue:work --stop-when-empty --sleep=0").AssertSuccessful()

	rows := waitRows(t, fake, "restocking", "inside plain job", "inside nested job")
	for message, row := range rows {
		if row["trace_id"] != rows["restocking"]["trace_id"] {
			t.Errorf("%s is in another workflow: %v", message, row)
		}
	}
}

// Each scheduled task is its own workflow, its jobs included.
func TestEachScheduledTaskIsAWorkflow(t *testing.T) {
	fake := newFake(t)
	app := bootWorkflow(t, fake, owlogs.TracerProvider(nil))
	app.Command("schedule:run").AssertSuccessful()
	app.Command("queue:work --stop-when-empty --sleep=0").AssertSuccessful()

	rows := waitRows(t, fake, "first task", "second task", "inside nested job")
	first, second := rows["first task"], rows["second task"]
	if first["trace_id"] == second["trace_id"] || first["span_id"] == second["span_id"] {
		t.Errorf("tasks share a workflow: %v and %v", first, second)
	}
	job := rows["inside nested job"]
	if job["trace_id"] != second["trace_id"] || job["parent_span_id"] != second["span_id"] {
		t.Errorf("job %v of task %v", job, second)
	}
}

func scheduleTasks(_ context.Context, s *schedule.Schedule) {
	s.Call("first", func(ctx context.Context) error {
		slog.InfoContext(ctx, "first task")

		return nil
	}).EveryMinute()
	s.Call("second", func(ctx context.Context) error {
		slog.InfoContext(ctx, "second task")
		_, err := queue.Dispatch(ctx, nestedStep{})

		return err
	}).EveryMinute()
}

// Listening to one type needs no variable and logs that type only.
func TestLogEventLogsOneType(t *testing.T) {
	fake := newFake(t)
	app := bootWorkflow(t, fake, owlogs.TracerProvider(nil))
	app.Command("stock:restock").AssertSuccessful()

	row := fake.wait(t, "event.dispatched: orderImported")
	if row["context"].(map[string]any)["event_short"] != "orderImported" {
		t.Errorf("event = %v", row)
	}
}
