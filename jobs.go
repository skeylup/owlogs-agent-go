package owlogs

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"time"

	"go.laravel.com/log"
	"go.laravel.com/queue"
	"go.laravel.com/schedule"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// attemptOf returns the running job, or nil outside one (queue.AttemptOf
// panics there).
func attemptOf(ctx context.Context) (attempt *queue.Attempt) {
	defer func() {
		if recover() != nil {
			attempt = nil
		}
	}()

	return queue.AttemptOf(ctx)
}

// fromJob fills the queue columns and links the job to the request that
// dispatched it.
func fromJob(ctx context.Context, attempt *queue.Attempt, out *row) {
	out.Origin = "queue"
	out.JobClass = attempt.Name()
	out.JobAttempt = attempt.Number()
	out.QueueName = attempt.Queue()
	out.ConnectionName = attempt.Connection()
	out.TraceID, _ = log.Hidden[string](ctx, hiddenTrace)
	if out.TraceID == "" {
		out.TraceID = cmp.Or(spanTrace(ctx), traceID(string(attempt.ID())))
	}
	out.SpanID = jobSpan(string(attempt.ID()), attempt.Number())
	out.ParentSpanID = dispatcherSpan(ctx, attempt)
}

// jobColumns fills a row of a worker event, whose context holds what the job's
// dispatcher handed down but not the attempt.
func (a *agent) jobColumns(ctx context.Context, job queue.JobInfo, out *row) {
	out.Origin = "queue"
	out.JobClass = job.Name
	out.JobAttempt = job.Attempt
	out.QueueName = job.Queue
	out.ConnectionName = job.Connection
	out.TraceID, _ = log.Hidden[string](ctx, hiddenTrace)
	if out.TraceID == "" {
		out.TraceID = traceID(string(job.ID))
	}
	out.SpanID = jobSpan(string(job.ID), job.Attempt)
	out.ParentSpanID, _ = log.Hidden[string](ctx, hiddenSpan)
	state, _ := a.attempts.get(string(job.ID))
	if state.unit != nil {
		out.unit, out.Measures = state.unit, state.unit.snapshot()
	}
	if state.hasIDs {
		out.TraceID, out.SpanID, out.ParentSpanID = state.ids.trace, state.ids.span, state.ids.parent
	}
}

func (a *agent) jobProcessed(ctx context.Context, event queue.JobProcessed) error {
	// The last event of an attempt. After the rows about the attempt, so that the last one carries its
	// measures.
	defer a.finishJob(ctx, event)
	if !a.settings.logJobs {
		return nil
	}
	switch {
	case event.Outcome == queue.Succeeded:
		a.event(ctx, slog.LevelInfo, "job.completed: "+event.Job.Name, func(out *row) {
			a.jobColumns(ctx, event.Job, out)
			out.DurationMS = event.Duration.Milliseconds()
		})
	case event.Outcome == queue.Retrying && a.settings.logJobReleases:
		// The attempt failed (an error, a panic or its timeout) and the job
		// goes back to the queue for another try.
		a.event(ctx, slog.LevelWarn, "job.released_after_exception: "+event.Job.Name, func(out *row) {
			a.jobColumns(ctx, event.Job, out)
			out.DurationMS = event.Duration.Milliseconds()
			out.Context = jobContext(event.Job)
		})
	}

	return nil
}

// finishJob ends the unit of work of a queued attempt.
func (a *agent) finishJob(ctx context.Context, event queue.JobProcessed) {
	id := string(event.Job.ID)
	work := newUnit("job", map[string]any{"job": event.Job.Name})
	if state, _ := a.attempts.get(id); state.unit != nil {
		work = state.unit
	}
	a.finishUnit(ctx, work, event.Duration, func(out *row) { a.jobColumns(ctx, event.Job, out) })
	a.attempts.end(id, event.Job.Attempt)
}

// taskStarting names the unit of a task of schedule:work, whose span has
// nothing above it to say so.
func (a *agent) taskStarting(ctx context.Context, event schedule.TaskStarting) error {
	if s, ok := trace.SpanFromContext(ctx).(*span); ok && s.unit != nil {
		s.unit.confirm("scheduled_task", map[string]any{"task": event.Task.Name})
	}

	return nil
}

func jobContext(job queue.JobInfo) map[string]any {
	return map[string]any{
		"job":        job.Name,
		"attempt":    job.Attempt,
		"queue":      job.Queue,
		"connection": job.Connection,
	}
}

func (a *agent) jobFailed(ctx context.Context, event queue.JobFailed) error {
	message := "job.failed: " + event.Job.Name
	if event.Err != nil {
		message += " — " + event.Err.Error()
	}
	a.event(ctx, slog.LevelError, message, func(out *row) { a.jobColumns(ctx, event.Job, out) })
	if timeout, ok := errors.AsType[*queue.TimeoutError](event.Err); ok && a.settings.logJobTimeouts {
		a.event(ctx, slog.LevelError, "job.timed_out: "+event.Job.Name, func(out *row) {
			a.jobColumns(ctx, event.Job, out)
			out.Context = jobContext(event.Job)
			out.Context["timeout_ms"] = timeout.Timeout.Milliseconds()
		})
	}

	return nil
}

// attemptIDs are the identifiers of a queued attempt, kept for the worker's
// events: they are raised outside the attempt's span.
type attemptIDs struct{ trace, span, parent string }

// jobStarted logs the attempt whose span just started (TracerProvider only),
// and returns the context the attempt runs with.
func (a *agent) jobStarted(ctx context.Context, s *span, name string, attributes []attribute.KeyValue) context.Context {
	job := &jobRun{name: name, started: time.Now()}
	for _, attr := range attributes {
		switch attr.Key {
		case "messaging.system":
			job.sync = attr.Value.AsString() == "sync"
		case "messaging.destination.name":
			job.queue = attr.Value.AsString()
		case "messaging.message.id":
			job.id = attr.Value.AsString()
		}
	}
	if job.id == "" {
		// A consumer span the application started itself.
		return ctx
	}
	s.job = job
	// A sync job called by another unit of work is measured in it.
	var work *unit
	if outer, _ := ctx.Value(unitKey{}).(*unit); !job.sync || outer == nil {
		work = newUnit("job", map[string]any{"job": name})
		ctx = context.WithValue(ctx, unitKey{}, work)
		if job.sync {
			s.unit = work
		}
	} else {
		s.outer = outer
	}
	job.ctx = ctx
	if !job.sync {
		ids := attemptIDs{}
		ids.trace, _ = log.Hidden[string](ctx, hiddenTrace)
		ids.trace = cmp.Or(ids.trace, spanTrace(ctx))
		ids.span, ids.parent = executionOf(s.context)
		if ids.parent == "" {
			// Dispatched without a span: Trace's identifiers tell.
			ids.parent, _ = log.Hidden[string](ctx, hiddenSpan)
		}
		a.attempts.put(attemptState{id: job.id, unit: work, ids: ids, hasIDs: true})
	}
	if a.settings.logJobs {
		a.event(ctx, slog.LevelInfo, "job.started: "+name, job.columns)
	}

	return ctx
}

// jobEnded logs how a sync job ended: the worker's events tell it for the
// queued ones.
func (a *agent) jobEnded(s *span) {
	job := s.job
	// Before the row about its end, which carries it.
	if s.outer != nil {
		s.outer.add(entry("job", time.Since(job.started), map[string]any{"job": job.name}), false)
	}
	if !job.sync || !a.settings.logJobs {
		return
	}
	level, message := slog.LevelInfo, "job.completed: "+job.name
	if failure := s.failure.Load(); failure != nil {
		level, message = slog.LevelError, "job.failed: "+job.name+" — "+*failure
	}
	a.event(job.ctx, level, message, func(out *row) {
		job.columns(out)
		out.DurationMS = time.Since(job.started).Milliseconds()
	})
}
