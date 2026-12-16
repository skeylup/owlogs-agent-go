package owlogs_test

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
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
	"go.laravel.com/schedule"
	"go.laravel.com/web"
	"go.opentelemetry.io/otel/trace"
)

type measuredJob struct{ Silent bool }

func (j measuredJob) Handle(ctx context.Context) error {
	if !j.Silent {
		slog.InfoContext(ctx, "job working")
	}
	owlogs.Checkpoint(ctx, "job.step", "n", 1)

	return nil
}

type measuredCommand struct{}

func (measuredCommand) Name() string        { return "measured:run" }
func (measuredCommand) Description() string { return "Measures" }

func (measuredCommand) Run(ctx context.Context, _ *console.Console) error {
	slog.InfoContext(ctx, "command working")

	return owlogs.Track(ctx, "command.step", func() error { return nil })
}

type silentCommand struct{}

func (silentCommand) Name() string        { return "measured:silent" }
func (silentCommand) Description() string { return "Measures without logging" }

func (silentCommand) Run(ctx context.Context, _ *console.Console) error {
	owlogs.Checkpoint(ctx, "silent.step")

	return nil
}

// sendCommand logs and measures nothing: its end sends what is buffered.
type sendCommand struct{}

func (sendCommand) Name() string                                { return "measured:send" }
func (sendCommand) Description() string                         { return "Sends" }
func (sendCommand) Run(context.Context, *console.Console) error { return nil }

// bootMeasures sends rows only when a command ends, so that a test sees them
// as they are once every unit of work has ended.
func bootMeasures(t *testing.T, fake *fakeOwlogs, tracing trace.TracerProvider, env map[string]string, handlers map[string]func(ctx context.Context)) *laraveltest.Client {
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
	cfg.Queue.Connections["inline"] = config.QueueConnection{Driver: "sync"}

	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	vars := map[string]string{
		"OWLOGS_API_KEY": "test-key", "OWLOGS_INGEST_URL": fake.URL,
		"OWLOGS_FLUSH_INTERVAL_MS": "600000", "OWLOGS_AUTO_ROUTE_MATCHED": "false", "LOG_LEVEL": "debug",
	}
	for name, value := range env {
		vars[name] = value
	}

	return laraveltest.New(t, laravel.Options{
		TracerProvider: tracing,
		Config:         cfg,
		Drivers:        drivers,
		Packages:       []laravel.Package{owlogs.New()},
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			for path, handle := range handlers {
				route.Get(path, func(r *web.Request) *web.Response {
					handle(r.Context())

					return web.Text("ok")
				})
			}
		}},
		Jobs:     []any{measuredJob{}, keptJob{}},
		Commands: []laravel.Command{measuredCommand{}, silentCommand{}, sendCommand{}},
		Schedule: func(_ context.Context, s *schedule.Schedule) {
			s.Call("tidy", func(ctx context.Context) error {
				slog.InfoContext(ctx, "task working")
				owlogs.Checkpoint(ctx, "task.step")

				return nil
			}).EveryMinute()
			if env["TEST_SCHEDULED_COMMAND"] != "" {
				s.Command("measured:run").EveryMinute()
			}
		},
		LogHandler: func(next slog.Handler, _ *config.Env) (slog.Handler, error) {
			slog.SetDefault(slog.New(next))

			return next, nil
		},
	}, laraveltest.Env(vars))
}

func sent(t *testing.T, app *laraveltest.Client, fake *fakeOwlogs) []map[string]any {
	t.Helper()
	app.Command("measured:send").AssertSuccessful()

	return fake.received()
}

func only(t *testing.T, rows []map[string]any, message string) map[string]any {
	t.Helper()
	var found []map[string]any
	for _, row := range rows {
		if text, _ := row["message"].(string); strings.HasPrefix(text, message) {
			found = append(found, row)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d rows start with %q in %v", len(found), message, rows)
	}

	return found[0]
}

// labels checks the shape of a row's measures and lists their labels.
func labels(t *testing.T, row map[string]any) string {
	t.Helper()
	list, _ := row["measures"].([]any)
	var names []string
	for _, item := range list {
		entry := item.(map[string]any)
		if _, ok := entry["duration_ms"].(float64); !ok || len(entry) != 3 {
			t.Errorf("entry = %v", entry)
		}
		if _, ok := entry["meta"].(map[string]any); !ok {
			t.Errorf("meta of %v", entry)
		}
		names = append(names, entry["label"].(string))
	}

	return strings.Join(names, " ")
}

func meta(row map[string]any, index int) map[string]any {
	return row["measures"].([]any)[index].(map[string]any)["meta"].(map[string]any)
}

func TestAMeasureRecordedAfterTheLastLineReachesTheServer(t *testing.T) {
	fake := newFake(t)
	app := bootMeasures(t, fake, nil, nil, map[string]func(context.Context){"/work": func(ctx context.Context) {
		owlogs.Checkpoint(ctx, "early")
		slog.InfoContext(ctx, "first line")
		owlogs.Start(ctx, "pdf", "pages", 3)
		slog.InfoContext(ctx, "last line")
		if _, ok := owlogs.Stop(ctx, "pdf", "api_token", "tok_1"); !ok {
			t.Error("pdf was not stopped")
		}
		if _, ok := owlogs.Stop(ctx, "never started"); ok {
			t.Error("a measure that never started was stopped")
		}
		want := errors.New("boom")
		if err := owlogs.Track(ctx, "api", func() error { return want }); err != want {
			t.Errorf("Track returned %v", err)
		}
	}})
	app.Get("/work").AssertOK()

	rows := sent(t, app, fake)
	if len(rows) != 2 {
		t.Fatalf("rows = %v", rows)
	}
	first, last := only(t, rows, "first line"), only(t, rows, "last line")
	if labels(t, first) != "early" || first["duration_ms"] != nil {
		t.Errorf("first = %v", first)
	}
	if labels(t, last) != "early pdf api request" {
		t.Errorf("last = %v", last)
	}
	pdf := meta(last, 1)
	if pdf["pages"] != float64(3) || pdf["api_token"] != "********" {
		t.Errorf("meta = %v", pdf)
	}
}

func TestARequestWithoutARowOfItsOwn(t *testing.T) {
	fake := newFake(t)
	app := bootMeasures(t, fake, nil, nil, map[string]func(context.Context){
		"/measured": func(ctx context.Context) { owlogs.Checkpoint(ctx, "cache_hit") },
		"/plain":    func(context.Context) {},
	})
	app.Get("/plain").AssertOK()
	app.Get("/measured").AssertOK()

	rows := sent(t, app, fake)
	row := only(t, rows, "owlogs.measures")
	if len(rows) != 1 || row["level_name"] != "INFO" || row["origin"] != "http" || row["uri"] != "GET /measured" || labels(t, row) != "cache_hit request" {
		t.Errorf("rows = %v", rows)
	}
}

func TestRowsAlreadySentAreNotAmended(t *testing.T) {
	fake := newFake(t)
	app := bootMeasures(t, fake, nil, map[string]string{"OWLOGS_FLUSH_INTERVAL_MS": "20"}, map[string]func(context.Context){"/slow": func(ctx context.Context) {
		slog.InfoContext(ctx, "gone")
		fake.wait(t, "gone")
		owlogs.Checkpoint(ctx, "late")
	}})
	app.Get("/slow").AssertOK()

	row := fake.wait(t, "owlogs.measures")
	if labels(t, row) != "late request" || fake.wait(t, "gone")["measures"] != nil || len(fake.received()) != 2 {
		t.Errorf("rows = %v", fake.received())
	}
}

func TestASyncJobIsMeasuredInItsRequest(t *testing.T) {
	for name, tracing := range map[string]trace.TracerProvider{"with TracerProvider": owlogs.TracerProvider(nil), "without": nil} {
		t.Run(name, func(t *testing.T) {
			fake := newFake(t)
			app := bootMeasures(t, fake, tracing, nil, map[string]func(context.Context){"/sync": func(ctx context.Context) {
				if err := queue.DispatchSync(ctx, measuredJob{}); err != nil {
					t.Error(err)
				}
				slog.InfoContext(ctx, "after the job")
				owlogs.Checkpoint(ctx, "after")
			}})
			app.Get("/sync").AssertOK()

			rows := sent(t, app, fake)
			// Without TracerProvider nothing tells that a sync job ran.
			want := "job.step after request"
			if tracing != nil {
				want = "job.step job after request"
			}
			only(t, rows, "after the job")
			// The last row of the request has them all.
			if row := rows[len(rows)-1]; labels(t, row) != want || row["duration_ms"] == nil {
				t.Errorf("last row = %v", row)
			}
			for _, row := range rows {
				if row["message"] == "owlogs.measures" {
					t.Errorf("an extra row: %v", row)
				}
			}
		})
	}
}

func TestAQueuedJobIsAUnitOfWork(t *testing.T) {
	for name, tracing := range map[string]trace.TracerProvider{"with TracerProvider": owlogs.TracerProvider(nil), "without": nil} {
		t.Run(name, func(t *testing.T) {
			fake := newFake(t)
			app := bootMeasures(t, fake, tracing, nil, map[string]func(context.Context){"/dispatch": func(ctx context.Context) {
				slog.InfoContext(ctx, "dispatching")
				if _, err := queue.Dispatch(ctx, measuredJob{}); err != nil {
					t.Error(err)
				}
			}})
			app.Get("/dispatch").AssertOK()
			app.Command("queue:work --stop-when-empty --sleep=0").AssertSuccessful()

			rows := sent(t, app, fake)
			done := only(t, rows, "job.completed")
			if labels(t, done) != "job.step job" || !strings.HasSuffix(meta(done, 1)["job"].(string), "measuredJob") {
				t.Errorf("completed = %v", done)
			}
			// The request's row, in the same trace, keeps its own.
			if row := only(t, rows, "dispatching"); labels(t, row) != "request" {
				t.Errorf("request = %v", row)
			}
			want := 3
			if tracing != nil {
				want = 4 // job.started
			}
			if len(rows) != want {
				t.Errorf("rows = %v", rows)
			}
		})
		t.Run(name+" and no row", func(t *testing.T) {
			fake := newFake(t)
			app := bootMeasures(t, fake, tracing, map[string]string{"OWLOGS_AUTO_JOBS": "false"}, nil)
			if _, err := queue.Dispatch(app.Context(), measuredJob{Silent: true}); err != nil {
				t.Fatal(err)
			}
			app.Command("queue:work --stop-when-empty --sleep=0").AssertSuccessful()

			rows := sent(t, app, fake)
			row := only(t, rows, "owlogs.measures")
			if len(rows) != 1 || row["origin"] != "queue" || row["job_class"] == nil || labels(t, row) != "job.step job" {
				t.Errorf("rows = %v", rows)
			}
		})
	}
}

func TestCommandsAndScheduledTasksAreUnitsOfWork(t *testing.T) {
	fake := newFake(t)
	app := bootMeasures(t, fake, owlogs.TracerProvider(nil), nil, nil)
	app.Command("measured:run").AssertSuccessful()

	rows := fake.received()
	if len(rows) != 1 || labels(t, rows[0]) != "command.step command" || meta(rows[0], 1)["command"] != "measured:run" {
		t.Fatalf("command rows = %v", rows)
	}

	app.Command("measured:silent").AssertSuccessful()
	rows = fake.received()
	if len(rows) != 2 || rows[1]["message"] != "owlogs.measures" || labels(t, rows[1]) != "silent.step command" {
		t.Fatalf("silent command rows = %v", rows)
	}

	app.Command("schedule:run").AssertSuccessful()
	rows = fake.received()
	task := only(t, rows, "task working")
	if len(rows) != 3 || labels(t, task) != "task.step scheduled_task" || meta(task, 1)["task"] != "tidy" {
		t.Errorf("task rows = %v", rows)
	}
}

func TestOutsideAUnitOfWorkMeasuresDoNothing(t *testing.T) {
	fake := newFake(t)
	app := bootMeasures(t, fake, nil, nil, nil)
	ctx := app.Context()
	for _, ctx := range []context.Context{ctx, context.Background()} {
		owlogs.Start(ctx, "a")
		owlogs.Checkpoint(ctx, "b")
		if _, ok := owlogs.Stop(ctx, "a"); ok {
			t.Error("recorded outside a unit of work")
		}
		ran := false
		if err := owlogs.Track(ctx, "c", func() error { ran = true; return nil }); err != nil || !ran {
			t.Error("Track did not run its function")
		}
	}

	if rows := sent(t, app, fake); len(rows) != 0 {
		t.Errorf("rows = %v", rows)
	}
}

func TestMeasuresFromManyGoroutines(t *testing.T) {
	fake := newFake(t)
	app := bootMeasures(t, fake, nil, map[string]string{"OWLOGS_FLUSH_INTERVAL_MS": "10"}, map[string]func(context.Context){"/busy": func(ctx context.Context) {
		var group sync.WaitGroup
		for range 20 {
			group.Go(func() {
				owlogs.Start(ctx, "shared")
				owlogs.Checkpoint(ctx, "point")
				slog.InfoContext(ctx, "busy")
				_ = owlogs.Track(ctx, "tracked", func() error { return nil })
				owlogs.Stop(ctx, "shared")
			})
		}
		group.Wait()
		slog.InfoContext(ctx, "all done")
	}})
	app.Get("/busy").AssertOK()

	rows := sent(t, app, fake)
	for _, row := range rows {
		if strings.HasSuffix(labels(t, row), " request") {
			return
		}
	}
	t.Errorf("no row has the final measures: %v", rows)
}
