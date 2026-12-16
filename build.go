package owlogs

import (
	"cmp"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/log"
	"go.laravel.com/web"
	"go.opentelemetry.io/otel/trace"
)

const (
	maxFrames   = 30
	maxTextSize = 16 << 10
)

var levelNames = []string{"DEBUG", "INFO", "NOTICE", "WARNING", "ERROR", "CRITICAL"}

// monolog converts a slog level to the numbers and names the server knows.
func monolog(level slog.Level) (int, string) {
	switch {
	case level < slog.LevelInfo:
		return 100, "DEBUG"
	case level < slog.LevelInfo+2:
		return 200, "INFO"
	case level < slog.LevelWarn:
		return 250, "NOTICE"
	case level < slog.LevelError:
		return 300, "WARNING"
	case level < slog.LevelError+4:
		return 400, "ERROR"
	default:
		return 500, "CRITICAL"
	}
}

func parseLevel(name string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "debug":
		return slog.LevelDebug
	case "notice":
		return slog.LevelInfo + 2
	case "warning", "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	case "critical", "alert", "emergency":
		return slog.LevelError + 4
	default:
		return slog.LevelInfo
	}
}

func parseRate(value string) (float64, bool) {
	rate, err := strconv.ParseFloat(value, 64)

	return rate, err == nil
}

// newRow is a row with what the context says about where it comes from.
func (a *agent) newRow(ctx context.Context, level slog.Level, message string, at time.Time) *row {
	number, name := monolog(level)
	if message == "" {
		message = "(empty message)"
	}
	s := a.settings
	out := &row{
		Message: cut(message, maxTextSize), Level: number, LevelName: name, LoggedAt: stamp(at),
		Count: 1, Channel: "laravel", Runtime: "go", Origin: "cli", TraceID: cmp.Or(spanTrace(ctx), a.processTrace),
		AppName: s.appName, AppEnv: s.appEnv, AppURL: s.appURL, GitSHA: s.gitSHA,
	}
	if attempt := attemptOf(ctx); attempt != nil {
		fromJob(ctx, attempt, out)
		out.UserID = userID(ctx)
	} else if state, ok := ctx.Value(requestKey{}).(*requestState); ok {
		a.fromRequest(ctx, state, out)
	} else if id := web.RequestID(ctx); id != "" {
		out.Origin, out.TraceID = "http", traceID(id)
	} else if trace, ok := log.Hidden[string](ctx, hiddenTrace); ok {
		out.TraceID = trace
		span, _ := log.Hidden[string](ctx, hiddenSpan)
		if ctx.Value(tracedKey{}) != nil {
			// A command or a task that called Trace.
			out.SpanID = span
		} else {
			// What a job was handed, outside its attempt: the worker
			// reporting the job's error.
			out.Origin, out.ParentSpanID = "queue", span
		}
	}

	// With TracerProvider, the span says which execution logs the row.
	if execution, dispatcher := executionOf(trace.SpanContextFromContext(ctx)); execution != "" {
		out.SpanID = execution
		// A job dispatched without a span keeps what Trace handed it.
		out.ParentSpanID = cmp.Or(dispatcher, out.ParentSpanID)
		if job := spanJob(ctx); job != nil && attemptOf(ctx) == nil {
			// Outside the attempt: the job's start, or the worker
			// reporting its error.
			job.columns(out)
		}
	}

	if u := a.unitOf(ctx); u != nil {
		out.unit, out.Measures = u, u.snapshot()
	}

	return out
}

// event logs one of the agent's own rows, to Owlogs only.
func (a *agent) event(ctx context.Context, level slog.Level, message string, change func(out *row)) {
	if level < a.settings.minLevel {
		return
	}
	out := a.newRow(ctx, level, message, time.Now())
	if change != nil {
		change(out)
	}
	a.push(out)
}

// describe adds the caller, the context and, for errors, the stack.
func (a *agent) describe(ctx context.Context, out *row, pc uintptr, attrs []slog.Attr) {
	all := append(log.Attrs(ctx), attrs...)
	values := map[string]any{}
	for _, attr := range all {
		addAttr(values, attr)
	}

	if frames := framesAt(pc); len(frames) > 0 {
		out.CallerFile, out.CallerLine, out.CallerMethod = frames[0].File, frames[0].Line, frames[0].Function
	}
	// Reported errors say where they were raised.
	location, _ := values["location"].(string)
	if file, line, ok := splitLocation(location); ok {
		out.CallerFile, out.CallerLine, out.CallerMethod = shorten(file), line, ""
		values["location"] = out.CallerFile + ":" + strconv.Itoa(line)
	}
	if id, ok := values["user_id"]; ok {
		out.UserID = stringify(id)
		delete(values, "user_id")
	}
	if id, ok := values["trace_id"].(string); ok {
		out.TraceID = id
		delete(values, "trace_id")
	}

	if out.Level >= 400 {
		a.stack(out, values)
	}
	delete(values, "stack")
	if len(values) > 0 {
		out.Context, _ = a.redact.value("", values).(map[string]any)
	}
}

// stack writes the trace in the layout of the other agents, so that the
// server groups errors by frame.
func (a *agent) stack(out *row, values map[string]any) {
	class, _ := values["type"].(string)
	if class == "" {
		if _, ok := values["error"]; !ok {
			return
		}
		class = "error"
	}
	if printed, ok := values["stack"].(string); ok {
		out.Frames = parseStack(printed)
	} else {
		out.Frames = callers()
	}

	var trace strings.Builder
	trace.WriteString(class + ": " + out.Message)
	if out.CallerFile != "" {
		trace.WriteString("\nin " + out.CallerFile + ":" + strconv.Itoa(out.CallerLine))
	}
	if cause, ok := values["error"].(string); ok && cause != out.Message {
		trace.WriteString("\nCaused by: " + cause)
	}
	trace.WriteString("\n")
	for i, f := range out.Frames {
		trace.WriteString("\n#" + strconv.Itoa(i) + " " + f.File + "(" + strconv.Itoa(f.Line) + "): " + f.Function)
	}
	out.Stacktrace = cut(trace.String(), maxTextSize)
}

func addAttr(into map[string]any, attr slog.Attr) {
	value := attr.Value.Resolve()
	if value.Kind() == slog.KindGroup {
		group := into
		if attr.Key != "" {
			existing, ok := into[attr.Key].(map[string]any)
			if !ok {
				existing = map[string]any{}
				into[attr.Key] = existing
			}
			group = existing
		}
		for _, child := range value.Group() {
			addAttr(group, child)
		}

		return
	}
	if attr.Key == "" {
		return
	}
	switch value.Kind() {
	case slog.KindDuration:
		into[attr.Key] = value.Duration().String()
	case slog.KindTime:
		into[attr.Key] = value.Time().UTC().Format(time.RFC3339Nano)
	default:
		into[attr.Key] = plain(value.Any())
	}
}

func stringify(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case uint64:
		return strconv.FormatUint(v, 10)
	case json.Number:
		return v.String()
	default:
		return ""
	}
}

func splitLocation(location string) (string, int, bool) {
	i := strings.LastIndexByte(location, ':')
	if i <= 0 {
		return "", 0, false
	}
	line, err := strconv.Atoi(location[i+1:])

	return location[:i], line, err == nil
}

func framesAt(pc uintptr) []frame {
	if pc == 0 {
		return nil
	}

	return walk([]uintptr{pc})
}

// callers is the stack of the code that logged, without the logging frames.
func callers() []frame {
	pcs := make([]uintptr, maxFrames*2)
	all := walk(pcs[:runtime.Callers(2, pcs)])
	out := all[:0]
	for _, f := range all {
		if !strings.HasPrefix(f.File, "log/") && !strings.Contains(f.File, "/log/slog/") && !strings.Contains(f.Function, "owlogs-agent-go.(*") {
			out = append(out, f)
		}
	}

	return out[:min(len(out), maxFrames)]
}

func walk(pcs []uintptr) []frame {
	var out []frame
	frames := runtime.CallersFrames(pcs)
	for {
		f, more := frames.Next()
		if f.File != "" {
			out = append(out, newFrame(f.File, f.Line, f.Function))
		}
		if !more {
			return out
		}
	}
}

// parseStack reads the output of debug.Stack: a function line then a
// tab-indented "file:line +0x.." line.
func parseStack(printed string) []frame {
	var out []frame
	lines := strings.Split(printed, "\n")
	for i := 0; i+1 < len(lines) && len(out) < maxFrames; i++ {
		location, ok := strings.CutPrefix(lines[i+1], "\t")
		if !ok {
			continue
		}
		location, _, _ = strings.Cut(location, " ")
		if file, line, ok := splitLocation(location); ok {
			function := lines[i]
			if open := strings.LastIndexByte(function, '('); open > 0 {
				function = function[:open]
			}
			out = append(out, newFrame(file, line, function))
		}
	}

	return out
}

func newFrame(file string, line int, function string) frame {
	dependency := strings.Contains(file, "/pkg/mod/") || strings.HasPrefix(file, runtime.GOROOT()+"/") ||
		strings.Contains(file, "/src/runtime/") || strings.Contains(file, "/src/log/")

	return frame{File: shorten(file), Line: line, Function: function, InApp: !dependency}
}

var workingDir, _ = os.Getwd()

// shorten keeps the paths of the build machine out of the rows.
func shorten(file string) string {
	if rest, ok := strings.CutPrefix(file, workingDir+"/"); ok && workingDir != "" && workingDir != "/" {
		return rest
	}
	if _, rest, ok := strings.Cut(file, "/pkg/mod/"); ok {
		return rest
	}
	if !strings.HasPrefix(file, "/") {
		return file
	}
	parts := strings.Split(file, "/")

	return strings.Join(parts[max(len(parts)-3, 0):], "/")
}
