package owlogs

import (
	"context"
	"crypto/rand"
	"strings"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/embedded"
	"go.opentelemetry.io/otel/trace/noop"
)

// Laravel Go gives packages no hook when a command, a task or a job starts,
// but it opens a span for each, and hands the span's context to the jobs they
// dispatch. TracerProvider keeps, in that context's tracestate, the execution
// at hand and the one that dispatched it: "owlogs=<execution>.<dispatcher>".
const stateKey = "owlogs"

// registered is the agent the spans report their jobs to, nil while the agent
// is off.
var registered atomic.Pointer[agent]

// TracerProvider links commands, scheduled tasks and jobs to their workflow
// without any call to Trace, and logs the start of every job:
//
//	laravel.Run(laravel.Options{
//		Packages:       []laravel.Package{owlogs.New()},
//		TracerProvider: owlogs.TracerProvider(nil),
//	})
//
// It exports nothing. With nil it replaces the OTLP exporter the framework
// builds from OTEL_* variables: an application that exports traces passes its
// own provider, which keeps receiving every span.
func TracerProvider(next trace.TracerProvider) trace.TracerProvider {
	return &provider{next: next}
}

type provider struct {
	embedded.TracerProvider

	next trace.TracerProvider
}

func (p *provider) Tracer(name string, options ...trace.TracerOption) trace.Tracer {
	t := &tracer{}
	if p.next != nil {
		t.next = p.next.Tracer(name, options...)
	}

	return t
}

// Shutdown flushes the application's provider when the application stops.
func (p *provider) Shutdown(ctx context.Context) error {
	if a := registered.Load(); a != nil {
		// The application is stopping: no more fetches of the rules.
		a.close()
	}
	if next, ok := p.next.(interface{ Shutdown(context.Context) error }); ok {
		return next.Shutdown(ctx)
	}

	return nil
}

type tracer struct {
	embedded.Tracer

	next trace.Tracer
}

// Start gives the span its execution: a request, a job and a span with no
// execution above it (a command, a task) are one of their own, any other span
// belongs to its parent's.
func (t *tracer) Start(ctx context.Context, name string, options ...trace.SpanStartOption) (context.Context, trace.Span) {
	a := registered.Load()
	if a == nil {
		// The agent is off: nothing but the application's own tracing.
		if t.next != nil {
			return t.next.Start(ctx, name, options...)
		}

		return ctx, noop.Span{}
	}
	config := trace.NewSpanStartConfig(options...)
	parent := trace.SpanContextFromContext(ctx)
	// Each task of schedule:run is a workflow of its own, as in the PHP
	// agent, not a part of the command's.
	above, _ := trace.SpanFromContext(ctx).(*span)
	task := above != nil && above.scheduler && config.SpanKind() == trace.SpanKindUnspecified
	if task {
		options = append(options, trace.WithNewRoot())
	}
	if task || config.NewRoot() {
		parent = trace.SpanContext{}
	}
	execution, dispatcher := executionOf(parent)
	kind := config.SpanKind()
	if execution == "" || kind == trace.SpanKindServer || kind == trace.SpanKindConsumer {
		dispatcher, execution = execution, newSpanID()
	}

	var inner trace.Span = noop.Span{}
	if t.next != nil {
		ctx, inner = t.next.Start(ctx, name, options...)
	}
	s := &span{Span: inner, context: inner.SpanContext(), scheduler: name == "schedule:run" && !parent.IsValid()}
	// Without a provider of its own, or with one that records nothing and
	// repeats its parent's identifiers, the span gets its own here.
	if !s.context.IsValid() || s.context.SpanID() == parent.SpanID() {
		s.context = spanContext(parent)
	}
	if state, err := s.context.TraceState().Insert(stateKey, execution+"."+dispatcher); err == nil {
		s.context = s.context.WithTraceState(state)
	}
	ctx = trace.ContextWithSpan(ctx, s)
	// What a command's span is named after.
	if kind == trace.SpanKindUnspecified {
		s.name = name
	}

	if kind == trace.SpanKindConsumer {
		ctx = a.jobStarted(ctx, s, name, config.Attributes())
	} else if kind == trace.SpanKindUnspecified && (task || above == nil && ctx.Value(unitKey{}) == nil) {
		// A task of schedule:run, or a span with nothing above it: a command
		// or a task, which "command finished" or TaskStarting will tell. A
		// command called by a unit of work is one measure of it, added at its
		// "command finished" line.
		s.unit = newUnit("", nil)
		if task {
			s.unit.confirm("scheduled_task", map[string]any{"task": name})
		}
		ctx = context.WithValue(ctx, unitKey{}, s.unit)
	}
	if s.unit != nil {
		s.unitContext = ctx
	}

	return ctx, s
}

// spanContext identifies a span under parent, or the first of a new trace.
func spanContext(parent trace.SpanContext) trace.SpanContext {
	config := trace.SpanContextConfig{
		TraceID:    parent.TraceID(),
		TraceFlags: parent.TraceFlags(),
		TraceState: parent.TraceState(),
	}
	if !parent.IsValid() {
		config.TraceID = trace.TraceID{}
		_, _ = rand.Read(config.TraceID[:])
		config.TraceFlags = trace.FlagsSampled
		config.TraceState = trace.TraceState{}
	}
	_, _ = rand.Read(config.SpanID[:])

	return trace.NewSpanContext(config)
}

// executionOf reads the execution of a span and the one that dispatched it,
// both "" for a span TracerProvider did not start.
func executionOf(context trace.SpanContext) (execution, dispatcher string) {
	execution, dispatcher, _ = strings.Cut(context.TraceState().Get(stateKey), ".")

	return cut(execution, idLength), cut(dispatcher, idLength)
}

type span struct {
	trace.Span

	context trace.SpanContext
	// scheduler is set on the span of the schedule:run command.
	scheduler bool
	// job is set on the span of a job's attempt.
	job  *jobRun
	name string
	// unit is the unit of work this span started, with its context.
	unit        *unit
	unitContext context.Context
	// outer is the unit of work a sync job runs inside, on its span.
	outer *unit
	// failure is the description the span was marked as failed with.
	failure atomic.Pointer[string]
}

func (s *span) SpanContext() trace.SpanContext { return s.context }

func (s *span) SetStatus(code codes.Code, description string) {
	if code == codes.Error {
		s.failure.Store(&description)
	}
	s.Span.SetStatus(code, description)
}

func (s *span) End(options ...trace.SpanEndOption) {
	s.Span.End(options...)
	a := registered.Load()
	if a == nil {
		return
	}
	if s.job != nil {
		a.jobEnded(s)
	}
	// A command's unit has already ended, at its "command finished" line.
	if s.unit != nil {
		a.finishUnit(s.unitContext, s.unit, time.Since(s.unit.started), nil)
	}
}

// jobRun is one attempt of a job, seen through its span.
type jobRun struct {
	ctx     context.Context
	id      string
	name    string
	queue   string
	sync    bool
	started time.Time
}

func (j *jobRun) columns(out *row) {
	out.Origin = "queue"
	out.JobClass = j.name
	out.QueueName = j.queue
	if j.sync {
		// A sync job has one attempt, and no event says how it ended.
		out.ConnectionName, out.JobAttempt = "sync", 1
	}
}

// spanJob is the job whose attempt's span ctx is in, or nil.
func spanJob(ctx context.Context) *jobRun {
	s, ok := trace.SpanFromContext(ctx).(*span)
	if !ok {
		return nil
	}

	return s.job
}
