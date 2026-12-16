package owlogs

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"

	"go.laravel.com/log"
	"go.laravel.com/queue"
	"go.opentelemetry.io/otel/trace"
)

// parentKey keeps, for one job attempt, the span that dispatched it once
// Trace hands the attempt's own span down.
type parentKey struct{}

// tracedKey marks the context of a command or a task that called Trace. It
// does not travel with jobs.
type tracedKey struct{}

type parentSpan struct {
	job  string
	span string
}

// Trace returns ctx ready to dispatch jobs: they join the workflow at hand and
// hang under the execution that dispatches them.
//
// A request does this on its own. Call it at the start of a command or a
// scheduled task that dispatches jobs, and in a job that dispatches others:
//
//	ctx = owlogs.Trace(ctx)
func Trace(ctx context.Context) context.Context {
	traceIDs, _ := log.Hidden[string](ctx, hiddenTrace)
	if attempt := attemptOf(ctx); attempt != nil {
		job := jobSpan(string(attempt.ID()), attempt.Number())
		if executionSpan(ctx) != "" {
			// TracerProvider already links this job.
			return ctx
		}
		if traceIDs == "" {
			traceIDs = cmp.Or(spanTrace(ctx), traceID(string(attempt.ID())))
		}
		ctx = context.WithValue(ctx, parentKey{}, parentSpan{job: job, span: dispatcherSpan(ctx, attempt)})

		return log.WithHidden(log.WithHidden(ctx, hiddenTrace, traceIDs), hiddenSpan, job)
	}
	if traceIDs != "" || executionSpan(ctx) != "" {
		// A request, a sync job's caller, an earlier call, or a span of
		// TracerProvider.
		return ctx
	}
	id := newSpanID()
	ctx = context.WithValue(ctx, tracedKey{}, true)

	traceIDs = cmp.Or(spanTrace(ctx), id+newSpanID()[:idLength-len(id)])

	return log.WithHidden(log.WithHidden(ctx, hiddenTrace, traceIDs), hiddenSpan, id)
}

// spanTrace is the trace of ctx's span, or "" without one. The framework
// hands it to the jobs, so their rows share it with their dispatcher's.
func spanTrace(ctx context.Context) string {
	span := trace.SpanContextFromContext(ctx)
	if !span.IsValid() {
		return ""
	}

	return cut(span.TraceID().String(), idLength)
}

// executionSpan is the execution TracerProvider gave ctx's span, or "".
func executionSpan(ctx context.Context) string {
	execution, _ := executionOf(trace.SpanContextFromContext(ctx))

	return execution
}

// jobSpan is the span of one attempt of a job. It comes from what every event
// about the attempt knows, so that all its rows agree.
func jobSpan(id string, attempt int) string {
	sum := sha256.Sum256([]byte(id + ":" + strconv.Itoa(attempt)))

	return hex.EncodeToString(sum[:spanBytes])
}

// dispatcherSpan is the span that dispatched the running attempt.
func dispatcherSpan(ctx context.Context, attempt *queue.Attempt) string {
	kept, ok := ctx.Value(parentKey{}).(parentSpan)
	if ok && kept.job == jobSpan(string(attempt.ID()), attempt.Number()) {
		return kept.span
	}
	span, _ := log.Hidden[string](ctx, hiddenSpan)

	return span
}
