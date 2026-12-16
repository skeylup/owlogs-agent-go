package owlogs

import (
	"context"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// withUnit is an agent in place and the context of a unit of work of its own.
func withUnit(t *testing.T) (*agent, *unit, context.Context) {
	t.Helper()
	a := quiet()
	registered.Store(a)
	t.Cleanup(func() { registered.Store(nil) })
	work := newUnit("request", map[string]any{})

	return a, work, context.WithValue(context.Background(), unitKey{}, work)
}

func TestAStartOnAFinishedUnitKeepsNothing(t *testing.T) {
	_, work, ctx := withUnit(t)
	work.end(time.Second)

	Start(ctx, "after the response")

	if len(work.pending) != 0 {
		t.Errorf("pending = %v", work.pending)
	}
}

func TestPendingMeasuresAreBounded(t *testing.T) {
	_, work, ctx := withUnit(t)

	for i := range maxMeasures + 10 {
		Start(ctx, strconv.Itoa(i))
	}

	if len(work.pending) != maxMeasures {
		t.Errorf("%d pending", len(work.pending))
	}
}

func TestTheAttemptsRememberedAreBoundedAndExpire(t *testing.T) {
	var store attemptStore
	for i := range maxAttempts + 10 {
		store.put(attemptState{id: strconv.Itoa(i), unit: newUnit("job", nil)})
	}
	if _, ok := store.get("0"); ok || len(store.byID) != maxAttempts || store.order.Len() != maxAttempts {
		t.Errorf("%d attempts, the oldest still there: %v", len(store.byID), ok)
	}

	for _, element := range store.byID {
		element.Value.(*attemptState).since = time.Now().Add(-2 * attemptTTL)
	}
	if _, ok := store.get("20"); ok {
		t.Error("an expired attempt is still there")
	}
	store.put(attemptState{id: "new"})
	if len(store.byID) != 1 || store.order.Len() != 1 {
		t.Errorf("%d attempts after they expired", len(store.byID))
	}
}

// A command called by a request logs its end with the request's context.
func TestACommandCalledByARequestIsMeasuredInIt(t *testing.T) {
	a, work, ctx := withUnit(t)

	ctx = trace.ContextWithSpan(ctx, &span{Span: noop.Span{}, name: "shop:sync"})

	slog.New(&handler{next: slog.DiscardHandler, agent: a}).
		DebugContext(ctx, commandFinished, "exit_code", 0, "duration_ms", 12.5)

	got := work.measures
	if len(got) != 1 || got[0].Label != "command" || got[0].DurationMS != 12.5 || got[0].Meta["command"] != "shop:sync" || work.recorded || work.done {
		t.Errorf("measures = %+v, recorded %v, done %v", got, work.recorded, work.done)
	}
	// The request goes on: nothing was sent for the command.
	if len(a.rows) != 0 {
		t.Errorf("%d rows", len(a.rows))
	}
}
