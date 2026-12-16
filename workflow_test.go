package owlogs_test

// A workflow is everything one request or command causes: its jobs, sync or
// queued, and the jobs those dispatch. Every row of it carries the same
// trace_id; each execution has its own span_id and points at its dispatcher
// with parent_span_id.

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"

	owlogs "github.com/skeylup/owlogs-agent-go"

	"go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/laraveltest"
	"go.laravel.com/queue"
	"go.laravel.com/routing"
	"go.laravel.com/web"
	"go.opentelemetry.io/otel/trace"
)

type syncStep struct{}

func (syncStep) Handle(ctx context.Context) error {
	slog.InfoContext(ctx, "inside sync job")

	return nil
}

type queuedStep struct{}

func (queuedStep) Handle(ctx context.Context) error {
	ctx = owlogs.Trace(ctx)
	slog.InfoContext(ctx, "inside queued job")
	_, err := queue.Dispatch(ctx, nestedStep{})

	return err
}

type nestedStep struct{}

func (nestedStep) Handle(ctx context.Context) error {
	slog.InfoContext(ctx, "inside nested job")

	return nil
}

type retriedStep struct{}

func (retriedStep) Handle(ctx context.Context) error {
	number := queue.AttemptOf(ctx).Number()
	slog.InfoContext(ctx, "trying", "number", number)
	if number == 1 {
		return errors.New("not yet")
	}

	return errors.New("the job gave up")
}

func (retriedStep) JobOptions() queue.Options { return queue.Options{Tries: 2} }

type importStock struct{}

func (importStock) Name() string        { return "stock:import" }
func (importStock) Description() string { return "Imports the stock" }

func (importStock) Run(ctx context.Context, _ *console.Console) error {
	ctx = owlogs.Trace(ctx)
	slog.InfoContext(ctx, "importing the stock")
	_, err := queue.Dispatch(ctx, nestedStep{})

	return err
}

func workflowRoutes(route *routing.Router, _ *config.Config) {
	route.Get("/orders", func(r *web.Request) *web.Response {
		slog.InfoContext(r.Context(), "before")
		if err := queue.DispatchSync(r.Context(), syncStep{}); err != nil {
			return web.Abort(500)
		}
		slog.InfoContext(r.Context(), "after sync job")
		for _, job := range []any{queuedStep{}, retriedStep{}} {
			if _, err := queue.Dispatch(r.Context(), job); err != nil {
				return web.Abort(500)
			}
		}
		slog.InfoContext(r.Context(), "end of request")

		return web.Text("ok")
	}).Name("orders")
}

// bootWorkflow runs the application with a real database queue, so that jobs
// go through their payload as in production.
func bootWorkflow(t *testing.T, fake *fakeOwlogs, tracing trace.TracerProvider) *laraveltest.Client {
	t.Helper()
	url := "sqlite://" + filepath.Join(t.TempDir(), "queue.sqlite")
	drivers := []db.Driver{sqlite.Driver}
	conn, err := db.Open(db.Config{URL: url}, drivers...)
	if err != nil {
		t.Fatal(err)
	}
	createJobTables(t, conn)
	_ = conn.Close()

	cfg := laraveltest.Config()
	cfg.Database.URL = url
	cfg.Queue.Default = "database"

	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })

	return laraveltest.New(t, laravel.Options{
		TracerProvider: tracing,
		Config:         cfg,
		Drivers:        drivers,
		Packages:       []laravel.Package{owlogs.New()},
		Routes:         laravel.Routes{Web: workflowRoutes},
		Jobs:           []any{syncStep{}, queuedStep{}, nestedStep{}, retriedStep{}, plainStep{}, silentStep{}, failingStep{}},
		Commands:       []laravel.Command{importStock{}, restock{}, failStock{}},
		Schedule:       scheduleTasks,
		Listeners:      []laravel.Listener{owlogs.LogEvent[orderImported]()},
		LogHandler: func(next slog.Handler, _ *config.Env) (slog.Handler, error) {
			slog.SetDefault(slog.New(next))

			return next, nil
		},
	}, laraveltest.Env(map[string]string{
		"OWLOGS_API_KEY": "test-key", "OWLOGS_INGEST_URL": fake.URL,
		"OWLOGS_FLUSH_INTERVAL_MS": "20", "LOG_LEVEL": "debug",
	}))
}

func createJobTables(t *testing.T, conn *db.DB) {
	t.Helper()
	ctx := t.Context()
	err := conn.Schema().Create(ctx, "jobs", func(table *db.Blueprint) {
		table.ID()
		table.String("queue").Index()
		table.LongText("payload")
		table.Integer("attempts").Default(0)
		table.Timestamp("reserved_at").Nullable()
		table.Timestamp("available_at")
		table.Timestamp("created_at")
	})
	if err != nil {
		t.Fatal(err)
	}
	err = conn.Schema().Create(ctx, "failed_jobs", func(table *db.Blueprint) {
		table.ID()
		table.String("job_id").Length(36).Unique()
		table.String("connection")
		table.String("queue")
		table.LongText("payload")
		table.LongText("error")
		table.Timestamp("failed_at")
	})
	if err != nil {
		t.Fatal(err)
	}
}

// waitRows returns the first row of each message, once all of them arrived.
func waitRows(t *testing.T, fake *fakeOwlogs, messages ...string) map[string]map[string]any {
	t.Helper()
	rows := map[string]map[string]any{}
	for _, message := range messages {
		rows[message] = fake.wait(t, message)
	}

	return rows
}

func TestARequestAndItsJobsAreOneWorkflow(t *testing.T) {
	fake := newFake(t)
	app := bootWorkflow(t, fake, nil)
	app.Get("/orders").AssertOK()
	app.Command("queue:work --stop-when-empty --sleep=0").AssertSuccessful()

	rows := waitRows(t, fake,
		"route.matched: GET /orders", "before", "after sync job", "end of request",
		"inside sync job", "inside queued job", "inside nested job")
	request := rows["before"]

	for _, message := range []string{"route.matched: GET /orders", "after sync job", "end of request"} {
		row := rows[message]
		if row["span_id"] != request["span_id"] || row["origin"] != "http" || row["parent_span_id"] != nil {
			t.Errorf("%s = %v", message, row)
		}
	}
	for _, message := range []string{"inside sync job", "inside queued job", "inside nested job"} {
		row := rows[message]
		if row["trace_id"] != request["trace_id"] || row["origin"] != "queue" || row["span_id"] == request["span_id"] {
			t.Errorf("%s = %v", message, row)
		}
	}
	queued, nested := rows["inside queued job"], rows["inside nested job"]
	if rows["inside sync job"]["parent_span_id"] != request["span_id"] || queued["parent_span_id"] != request["span_id"] {
		t.Errorf("sync %v queued %v", rows["inside sync job"], queued)
	}
	if nested["parent_span_id"] != queued["span_id"] {
		t.Errorf("nested hangs under %v, want %v", nested["parent_span_id"], queued["span_id"])
	}

	// The second attempt of the retried job ends after the nested job.
	fake.wait(t, "the job gave up")

	// The worker's rows about an attempt agree with the attempt's own.
	spans := map[any]bool{}
	for _, row := range fake.received() {
		if row["message"] == "trying" {
			if row["trace_id"] != request["trace_id"] || row["parent_span_id"] != request["span_id"] {
				t.Errorf("retry = %v", row)
			}
			spans[row["span_id"]] = true
		}
		if row["job_class"] == queued["job_class"] && row["span_id"] != queued["span_id"] {
			t.Errorf("queued = %v", row)
		}
	}
	// The worker reports the last error outside the attempt: it is still the
	// job's, in the request's workflow.
	report := fake.wait(t, "the job gave up")
	if report["trace_id"] != request["trace_id"] || report["origin"] != "queue" || report["parent_span_id"] != request["span_id"] {
		t.Errorf("report = %v", report)
	}
	if len(spans) != 2 {
		t.Errorf("a span per attempt, got %v", spans)
	}
}

func TestACommandAndItsJobsAreOneWorkflow(t *testing.T) {
	fake := newFake(t)
	app := bootWorkflow(t, fake, nil)
	app.Command("stock:import").AssertSuccessful()
	app.Command("queue:work --stop-when-empty --sleep=0").AssertSuccessful()

	rows := waitRows(t, fake, "importing the stock", "inside nested job")
	command, job := rows["importing the stock"], rows["inside nested job"]
	if command["origin"] != "cli" || command["span_id"] == nil {
		t.Errorf("command = %v", command)
	}
	if job["trace_id"] != command["trace_id"] || job["parent_span_id"] != command["span_id"] {
		t.Errorf("job = %v", job)
	}
}
