package owlogs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	owlogs "github.com/skeylup/owlogs-agent-go"

	"go.laravel.com/queue"
	"go.opentelemetry.io/otel/trace"
)

// size is how long the server finds the measures of a row.
func size(t *testing.T, row map[string]any) int {
	t.Helper()
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(row["measures"]); err != nil {
		t.Fatal(err)
	}

	return encoded.Len() - 1
}

var keep func(ctx context.Context)

type keptJob struct{ Measures bool }

func (j keptJob) Handle(ctx context.Context) error {
	keep(ctx)
	if j.Measures {
		owlogs.Checkpoint(ctx, "job.step")
		// A context that cannot end, while the job runs.
		owlogs.Checkpoint(context.WithoutCancel(ctx), "detached")
	}

	return nil
}

func TestAQueuedAttemptIsForgottenOnceItEnds(t *testing.T) {
	for name, tracing := range map[string]trace.TracerProvider{"with TracerProvider": owlogs.TracerProvider(nil), "without": nil} {
		t.Run(name, func(t *testing.T) {
			fake := newFake(t)
			var kept context.Context
			app := bootMeasures(t, fake, tracing, map[string]string{"OWLOGS_AUTO_JOBS": "false"}, nil)
			// A job that measures nothing, so that no unit exists when it
			// ends, and one that does.
			for _, silent := range []bool{true, false} {
				keep = func(ctx context.Context) { kept = ctx }
				if _, err := queue.Dispatch(app.Context(), keptJob{Measures: !silent}); err != nil {
					t.Fatal(err)
				}
				app.Command("queue:work --stop-when-empty --sleep=0").AssertSuccessful()
				for _, late := range []context.Context{kept, context.WithoutCancel(kept)} {
					owlogs.Checkpoint(late, "late")
					owlogs.Start(late, "late")
					_ = owlogs.Track(late, "late", func() error { return nil })
					slog.InfoContext(late, "late line")
				}
				if count := owlogs.TrackedAttempts(); count != 0 {
					t.Errorf("silent %v: %d attempts still tracked", silent, count)
				}
			}
		})
		t.Run(name+" on a sync connection of another name", func(t *testing.T) {
			fake := newFake(t)
			app := bootMeasures(t, fake, tracing, nil, map[string]func(context.Context){"/inline": func(ctx context.Context) {
				if _, err := queue.OnConnection("inline").Dispatch(ctx, measuredJob{}); err != nil {
					t.Error(err)
				}
			}})
			app.Get("/inline").AssertOK()
			// Outside any unit of work too.
			if _, err := queue.OnConnection("inline").Dispatch(app.Context(), measuredJob{}); err != nil {
				t.Fatal(err)
			}

			if count := owlogs.TrackedAttempts(); count != 0 {
				t.Errorf("%d attempts still tracked", count)
			}
		})
	}
}

func TestMeasuresStayUnderTheSizeTheServerKeeps(t *testing.T) {
	fake := newFake(t)
	app := bootMeasures(t, fake, nil, nil, map[string]func(context.Context){"/big": func(ctx context.Context) {
		for range 100 {
			owlogs.Checkpoint(ctx, "big", "text", strings.Repeat("é<", 300))
		}
		slog.InfoContext(ctx, "done")
	}})
	app.Get("/big").AssertOK()

	row := only(t, sent(t, app, fake), "done")
	names := labels(t, row)
	if n := size(t, row); n > 30000 || n < 27000 || !strings.HasPrefix(names, "big ") || !strings.HasSuffix(names, " big request") {
		t.Errorf("%d bytes: %s", n, names)
	}
}

func TestARowCopiesTheMeasuresOnlyWhileTheyAreSmall(t *testing.T) {
	fake := newFake(t)
	app := bootMeasures(t, fake, nil, nil, map[string]func(context.Context){"/grow": func(ctx context.Context) {
		owlogs.Checkpoint(ctx, "small")
		slog.InfoContext(ctx, "while small")
		owlogs.Checkpoint(ctx, "large", "text", strings.Repeat("x", 5000))
		slog.InfoContext(ctx, "once large")
		slog.InfoContext(ctx, "the last one")
	}})
	app.Get("/grow").AssertOK()

	rows := sent(t, app, fake)
	if row := only(t, rows, "while small"); labels(t, row) != "small" {
		t.Errorf("while small = %v", row)
	}
	if row := only(t, rows, "once large"); row["measures"] != nil {
		t.Errorf("once large = %v", labels(t, row))
	}
	if row := only(t, rows, "the last one"); labels(t, row) != "small large request" {
		t.Errorf("last = %v", labels(t, row))
	}
}

func TestACommandRunByAScheduledTaskIsMeasuredInIt(t *testing.T) {
	fake := newFake(t)
	app := bootMeasures(t, fake, owlogs.TracerProvider(nil), map[string]string{"TEST_SCHEDULED_COMMAND": "1"}, nil)
	app.Command("schedule:run").AssertSuccessful()

	rows := fake.received()
	for _, row := range rows {
		if row["measures"] == nil || labels(t, row) != "command.step command scheduled_task" {
			continue
		}
		if meta(row, 1)["command"] != "measured:run" || row["duration_ms"] == nil {
			t.Errorf("row = %v", row)
		}

		return
	}
	t.Errorf("no row has the command in its task: %v", rows)
}

// A batch the server refused for sure is still the agent's: its rows take the
// measures. One it may have stored does not change.
func TestRowsPutBackAfterAFailedSend(t *testing.T) {
	for name, test := range map[string]struct {
		status int
		extra  bool
	}{"unavailable": {503, false}, "rate limited": {429, false}, "server error": {500, true}} {
		t.Run(name, func(t *testing.T) {
			stderr(t)
			fake := newFake(t)
			fake.replies = []http.HandlerFunc{reply(test.status, "", "Retry-After", "1")}
			app := bootMeasures(t, fake, nil, map[string]string{"OWLOGS_FLUSH_INTERVAL_MS": "20"}, map[string]func(context.Context){"/outage": func(ctx context.Context) {
				slog.InfoContext(ctx, "kept")
				waitFor(t, "the refusal", func() bool { return len(fake.requests()) == 1 })
				time.Sleep(200 * time.Millisecond)
				owlogs.Checkpoint(ctx, "late")
			}})
			app.Get("/outage").AssertOK()

			rows := sent(t, app, fake)
			if test.extra {
				if len(rows) != 2 || only(t, rows, "kept")["measures"] != nil || labels(t, only(t, rows, "owlogs.measures")) != "late request" {
					t.Errorf("rows = %v", rows)
				}
			} else if len(rows) != 1 || labels(t, rows[0]) != "late request" {
				t.Errorf("rows = %v", rows)
			}
		})
	}
}
