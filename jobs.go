package owlogs

import (
	"context"
	"log/slog"

	"go.laravel.com/log"
	"go.laravel.com/queue"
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
		out.TraceID = traceID(string(attempt.ID()))
	}
	out.ParentSpanID, _ = log.Hidden[string](ctx, hiddenSpan)
}

// jobColumns fills a row of a worker event, whose context holds what the job's
// dispatcher handed down but not the attempt.
func jobColumns(ctx context.Context, job queue.JobInfo, out *row) {
	out.Origin = "queue"
	out.JobClass = job.Name
	out.JobAttempt = job.Attempt
	out.QueueName = job.Queue
	out.ConnectionName = job.Connection
	out.TraceID, _ = log.Hidden[string](ctx, hiddenTrace)
	if out.TraceID == "" {
		out.TraceID = traceID(string(job.ID))
	}
	out.ParentSpanID, _ = log.Hidden[string](ctx, hiddenSpan)
}

func (a *agent) jobProcessed(ctx context.Context, event queue.JobProcessed) error {
	if event.Outcome != queue.Succeeded {
		return nil
	}
	a.event(ctx, slog.LevelInfo, "job.completed: "+event.Job.Name, func(out *row) {
		jobColumns(ctx, event.Job, out)
		out.DurationMS = event.Duration.Milliseconds()
	})

	return nil
}

func (a *agent) jobFailed(ctx context.Context, event queue.JobFailed) error {
	message := "job.failed: " + event.Job.Name
	if event.Err != nil {
		message += " — " + event.Err.Error()
	}
	a.event(ctx, slog.LevelError, message, func(out *row) { jobColumns(ctx, event.Job, out) })

	return nil
}
