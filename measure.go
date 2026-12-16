package owlogs

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"slices"
	"sync"
	"time"
)

const (
	// measuresMessage is the row of a unit of work none of whose rows is
	// still here to carry its measures.
	measuresMessage = "owlogs.measures"
	// maxMeasures caps the measures of one unit, and those started and not
	// stopped yet.
	maxMeasures = 500
	// measuresBudget caps the JSON of a unit's measures, in bytes: over 32768
	// the server replaces the whole list with {"_truncated":true}.
	measuresBudget = 30000
	// snapshotBudget is how large the list of a unit still running may be to
	// be copied on the rows it logs.
	snapshotBudget = 4096
)

// measure is one entry of the measures of a row.
type measure struct {
	Label      string         `json:"label"`
	DurationMS float64        `json:"duration_ms"`
	Meta       map[string]any `json:"meta"`
	// size is the length of its JSON.
	size int
}

type unitKey struct{}

// unit is one unit of work (a request, a command, a scheduled task or a
// queued job) and what was measured in it. A sync job or a command called by
// another unit has none of its own: it is one entry of that unit's.
type unit struct {
	// kind is the label of the unit's own measure, "" for a span that is
	// neither a command nor a task (a tick, say).
	kind    string
	meta    map[string]any
	started time.Time

	mu sync.Mutex
	// measures is only appended to or copied, so a slice of it never changes.
	measures []measure
	// bytes is the size of each measure and of its separator.
	bytes   int
	pending map[string]pendingMeasure
	// recorded is set once the application measured something itself.
	recorded bool
	done     bool
}

type pendingMeasure struct {
	started time.Time
	args    []any
}

func newUnit(kind string, meta map[string]any) *unit {
	return &unit{kind: kind, meta: meta, started: time.Now()}
}

// Start begins the measure called label in the unit of work of ctx; Stop ends
// it. Starting a label again restarts it. args are pairs or [slog.Attr], as
// in [slog.Info], and become the measure's meta, secrets masked.
//
// Outside a request, a command, a scheduled task or a job, and once it has
// ended (work that runs after the response, say), Start, Stop, Track and
// Checkpoint record nothing. Commands and scheduled tasks need
// [TracerProvider].
func Start(ctx context.Context, label string, args ...any) {
	u := measuredUnit(ctx)
	if u == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if _, again := u.pending[label]; u.done || !again && len(u.pending) >= maxMeasures {
		return
	}
	if u.pending == nil {
		u.pending = map[string]pendingMeasure{}
	}
	u.pending[label] = pendingMeasure{started: time.Now(), args: args}
}

// Stop ends the measure Start began and records it, args added to Start's. It
// reports false when there is no such measure.
func Stop(ctx context.Context, label string, args ...any) (time.Duration, bool) {
	u := measuredUnit(ctx)
	if u == nil {
		return 0, false
	}
	u.mu.Lock()
	began, ok := u.pending[label]
	delete(u.pending, label)
	u.mu.Unlock()
	if !ok {
		return 0, false
	}
	duration := time.Since(began.started)
	u.record(label, duration, append(began.args[:len(began.args):len(began.args)], args...))

	return duration, true
}

// Track measures fn and returns its error. The measure is recorded even when
// fn fails or panics.
//
//	err := owlogs.Track(ctx, "call_api", func() error { return client.Sync(ctx) })
func Track(ctx context.Context, label string, fn func() error, args ...any) error {
	if u := measuredUnit(ctx); u != nil {
		started := time.Now()
		defer func() { u.record(label, time.Since(started), args) }()
	}

	return fn()
}

// Checkpoint records an instant, without a duration.
func Checkpoint(ctx context.Context, label string, args ...any) {
	if u := measuredUnit(ctx); u != nil {
		u.record(label, 0, args)
	}
}

// measuredUnit is the unit a measure of ctx goes to, or nil.
func measuredUnit(ctx context.Context) *unit {
	a := registered.Load()
	if a == nil {
		return nil
	}
	if u := a.unitOf(ctx); u != nil {
		return u
	}
	// Without TracerProvider nothing tells a queued job started: its unit
	// begins with its first measure. The worker cancels the context of an
	// attempt once it ran, which must not begin one then.
	if attempt := attemptOf(ctx); attempt != nil && !a.isSync(attempt.Connection()) && ctx.Err() == nil {
		return a.attempts.begin(string(attempt.ID()), attempt.Number(), ctx.Done() == nil,
			newUnit("job", map[string]any{"job": attempt.Name()}))
	}

	return nil
}

// unitOf is the unit of work ctx is in, or nil.
func (a *agent) unitOf(ctx context.Context) *unit {
	if u, ok := ctx.Value(unitKey{}).(*unit); ok {
		return u
	}
	if attempt := attemptOf(ctx); attempt != nil && !a.isSync(attempt.Connection()) {
		state, _ := a.attempts.get(string(attempt.ID()))

		return state.unit
	}

	return nil
}

// isSync tells whether the jobs of a connection run where they are dispatched,
// so that no worker event ever ends them.
func (a *agent) isSync(connection string) bool {
	return connection == "sync" || a.settings.syncConnections[connection]
}

// confirm says what the unit of a span is, once known.
func (u *unit) confirm(kind string, meta map[string]any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.kind == "" {
		u.kind, u.meta = kind, meta
	}
}

// record adds a measure of the application.
func (u *unit) record(label string, duration time.Duration, args []any) {
	values := map[string]any{}
	record := slog.NewRecord(time.Time{}, slog.LevelInfo, "", 0)
	record.Add(args...)
	record.Attrs(func(attr slog.Attr) bool {
		addAttr(values, attr)

		return true
	})
	if a := registered.Load(); a != nil {
		values, _ = a.redact.value("", values).(map[string]any)
	}

	u.add(entry(label, duration, values), true)
}

// add appends a measure while the unit runs and the list stays under its
// limits. own marks one the application recorded.
func (u *unit) add(m measure, own bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.done {
		return
	}
	u.recorded = u.recorded || own
	// 2 for the brackets, less the separator of the first.
	if m.size > 0 && len(u.measures) < maxMeasures && u.bytes+m.size+2 <= measuresBudget {
		u.measures = append(u.measures, m)
		u.bytes += m.size + 1
	}
}

// entry is a measure and the size of its JSON as the server writes it, 0 when
// it cannot be encoded.
func entry(label string, duration time.Duration, meta map[string]any) measure {
	m := measure{Label: label, DurationMS: math.Round(float64(duration.Microseconds())/10) / 100, Meta: meta}
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	// The server does not count "<" as the six bytes of an HTML escape.
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(m); err == nil {
		// Without the newline.
		m.size = encoded.Len() - 1
	}

	return m
}

// snapshot is what a row logged now carries: every measure so far, or nothing
// once they are too large to be repeated on each row.
func (u *unit) snapshot() []measure {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.bytes+1 > snapshotBudget {
		return nil
	}

	return slices.Clip(u.measures)
}

// end adds the unit's own measure and returns them all, whether the
// application recorded some, and false when the unit had already ended.
func (u *unit) end(duration time.Duration) ([]measure, bool, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.done {
		return nil, false, false
	}
	u.done, u.pending = true, nil
	if u.kind != "" {
		own := entry(u.kind, duration, u.meta)
		// The unit's own measure is always kept: the latest others make room.
		keep, size := len(u.measures), u.bytes
		for keep > 0 && size+own.size+2 > measuresBudget {
			keep--
			size -= u.measures[keep].size + 1
		}
		u.measures = append(u.measures[:keep:keep], own)
		u.bytes = size + own.size + 1
	}

	return slices.Clip(u.measures), u.recorded, true
}

// finishUnit ends a unit of work: its measures and duration go to the last row
// of its workflow still buffered. Without one, a row is added only for what
// the application measured itself. columns completes that row.
func (a *agent) finishUnit(ctx context.Context, u *unit, duration time.Duration, columns func(out *row)) {
	measures, recorded, ok := u.end(duration)
	if !ok || len(measures) == 0 {
		return
	}
	out := a.newRow(ctx, slog.LevelInfo, measuresMessage, time.Now())
	if columns != nil {
		columns(out)
	}
	// At least 1: 0 would be left out of the row.
	out.unit, out.Measures, out.DurationMS = u, measures, max(duration.Milliseconds(), 1)
	if !a.amend(out) && recorded && a.settings.minLevel <= slog.LevelInfo {
		a.push(out)
	}
}

// amend gives the measures of last to the newest buffered row of its trace,
// leaving alone the rows the server may already have and those of another unit
// that shares the trace (a job and the request that dispatched it). A row that
// knows no unit must come from the same execution.
func (a *agent) amend(last *row) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := len(a.rows) - 1; i >= 0; i-- {
		kept := a.rows[i]
		ours := kept.unit == last.unit || kept.unit == nil && kept.SpanID == last.SpanID
		if kept.taken || kept.TraceID != last.TraceID || !ours {
			continue
		}
		kept.Measures = last.Measures
		if kept.DurationMS == 0 {
			kept.DurationMS = last.DurationMS
		}
		// Its batch, refused and waiting, is encoded again.
		if a.unsent != nil && slices.Contains(a.unsent.rows, kept) {
			a.unsent = nil
		}

		return true
	}

	return false
}
