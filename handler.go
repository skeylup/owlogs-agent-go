package owlogs

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.laravel.com/web"
	"go.opentelemetry.io/otel/trace"
)

const (
	// The framework logs this line when a command ends, serve and queue:work
	// included: the last chance to send before the process exits.
	commandFinished = "command finished"
	queryLine       = "query"
	exitFlush       = 5 * time.Second
	messageSQL      = 100
	contextSQL      = 500
)

// outgoingLine matches the framework's debug line of an outgoing request.
var outgoingLine = regexp.MustCompile(`^[A-Z]+ https?://\S+ (\d{3}|failed)$`)

// handler passes every record to the application's handler and copies it to
// the agent.
type handler struct {
	next  slog.Handler
	agent *agent
	// attrs are those of With, already nested in their groups.
	attrs  []slog.Attr
	groups []string
}

// Enabled lets debug records through: query, outgoing request and command
// lines are read by the agent even when the application does not write them.
func (h *handler) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= slog.LevelDebug || h.next.Enabled(ctx, level)
}

func (h *handler) Handle(ctx context.Context, record slog.Record) error {
	var err error
	if h.next.Enabled(ctx, record.Level) {
		err = h.next.Handle(ctx, record.Clone())
	}

	attrs := slices.Clone(h.attrs)
	record.Attrs(func(attr slog.Attr) bool {
		attrs = append(attrs, nest(h.groups, attr))

		return true
	})
	h.agent.capture(ctx, record, attrs)

	return err
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clone := *h
	clone.next = h.next.WithAttrs(attrs)
	clone.attrs = slices.Clone(h.attrs)
	for _, attr := range attrs {
		clone.attrs = append(clone.attrs, nest(h.groups, attr))
	}

	return &clone
}

func (h *handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	clone := *h
	clone.next = h.next.WithGroup(name)
	clone.groups = append(slices.Clone(h.groups), name)

	return &clone
}

func nest(groups []string, attr slog.Attr) slog.Attr {
	for i := len(groups) - 1; i >= 0; i-- {
		attr = slog.Attr{Key: groups[i], Value: slog.GroupValue(attr)}
	}

	return attr
}

func (a *agent) capture(ctx context.Context, record slog.Record, attrs []slog.Attr) {
	// Nothing the agent does may panic the application's log call.
	defer func() {
		if recovered := recover(); recovered != nil {
			warn("a record was not captured: %v", recovered)
		}
	}()
	if record.Level <= slog.LevelDebug {
		switch {
		case record.Message == commandFinished:
			s, _ := trace.SpanFromContext(ctx).(*span)
			own := s != nil && s.unit != nil
			// The unit of work that called the command, if one did.
			var outer *unit
			if !own {
				outer = a.unitOf(ctx)
			}
			if outer == nil && outsideWork(ctx, attrs) {
				defer func() {
					flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), exitFlush)
					defer cancel()
					a.flush(flushCtx, true)
				}()
			}
			switch {
			case own:
				// Deferred after the flush, so it runs before it: the
				// command's span ends once its rows are gone.
				s.unit.confirm("command", map[string]any{"command": s.name})
				defer func() { a.finishUnit(ctx, s.unit, time.Since(s.unit.started), nil) }()
			case outer != nil:
				outer.add(calledCommand(s, attrs), false)
			}
		case record.Message == queryLine:
			a.slowQuery(ctx, attrs)
		case outgoingLine.MatchString(record.Message):
			a.outgoing(ctx, record.Message, attrs)
		}
	}
	if record.Level < a.settings.minLevel {
		return
	}

	out := a.newRow(ctx, record.Level, record.Message, record.Time)
	a.describe(ctx, out, record.PC, attrs)
	a.push(out)
}

// calledCommand is the measure of a command another unit of work called, from
// its span and the framework's line about its end. Only its span has its name:
// without TracerProvider the measure has none.
func calledCommand(s *span, attrs []slog.Attr) measure {
	meta := map[string]any{}
	if s != nil && s.name != "" {
		meta["command"] = s.name
	}
	var duration time.Duration
	if value, ok := find(attrs, "duration_ms"); ok && value.Kind() == slog.KindFloat64 {
		duration = time.Duration(value.Float64() * float64(time.Millisecond))
	}

	return entry("command", duration, meta)
}

// outsideWork tells a command of the process from one a request or a job
// called, which must not wait for a send.
func outsideWork(ctx context.Context, attrs []slog.Attr) bool {
	_, exited := find(attrs, "exit_code")
	_, serving := ctx.Value(requestKey{}).(*requestState)

	return exited && !serving && web.RequestID(ctx) == "" && attemptOf(ctx) == nil
}

func find(attrs []slog.Attr, key string) (slog.Value, bool) {
	for _, attr := range attrs {
		if attr.Key == key {
			return attr.Value.Resolve(), true
		}
	}

	return slog.Value{}, false
}

func (a *agent) slowQuery(ctx context.Context, attrs []slog.Attr) {
	duration, ok := find(attrs, "duration_ms")
	if !ok || duration.Kind() != slog.KindFloat64 || a.settings.slowQuery <= 0 {
		return
	}
	ms := duration.Float64()
	if ms < float64(a.settings.slowQuery.Milliseconds()) {
		return
	}
	sql, _ := find(attrs, "sql")
	text := sql.String()
	a.event(ctx, slog.LevelWarn, fmt.Sprintf("db.slow_query: %.0fms — %s", ms, cut(text, messageSQL)), func(out *row) {
		out.DurationMS = int64(ms)
		out.Context = map[string]any{"sql": cut(text, contextSQL)}
	})
}

func (a *agent) outgoing(ctx context.Context, line string, attrs []slog.Attr) {
	if !a.settings.logOutgoingFailures {
		return
	}
	parts := strings.Fields(line)
	// The query string may hold credentials.
	url, _, _ := strings.Cut(parts[1], "?")
	message := ""
	if parts[2] == "failed" {
		message = "http.connection_failed: " + parts[0] + " " + url
	} else if status, ok := find(attrs, "status"); ok && status.Kind() == slog.KindInt64 && status.Int64() >= 400 {
		message = fmt.Sprintf("http.error: %d %s %s", status.Int64(), parts[0], url)
	}
	if message != "" {
		a.event(ctx, slog.LevelError, message, nil)
	}
}
