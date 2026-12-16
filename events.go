package owlogs

import (
	"context"
	"encoding/json"
	"log/slog"
	"path"
	"reflect"
	"slices"
	"strings"

	"go.laravel.com"
)

const (
	frameworkModule = "go.laravel.com"
	// maxEventData is the most an event's fields may weigh in its row.
	maxEventData = 4 << 10
)

// LogEvent logs `event.dispatched: <Type>` each time an event of type E is
// dispatched:
//
//	Listeners: []laravel.Listener{owlogs.LogEvent[events.OrderPlaced]()},
//
// Listening to one type costs nothing else, unlike
// OWLOGS_AUTO_EVENT_DISPATCH, which already logs every event when it is on.
func LogEvent[E any]() laravel.Listener {
	return laravel.ListenAtDispatch(func(ctx context.Context, event E) error {
		if a := registered.Load(); a != nil && !a.settings.logEvents {
			return a.eventDispatched(ctx, event)
		}

		return nil
	})
}

// eventDispatched logs the application's events, as the PHP agent does: the
// framework's own (queue, schedule, model events) are left out.
func (a *agent) eventDispatched(ctx context.Context, event any) error {
	t := reflect.TypeOf(event)
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil || t.PkgPath() == frameworkModule || strings.HasPrefix(t.PkgPath(), frameworkModule+"/") {
		return nil
	}
	// A generic type's name ends with its arguments.
	name, _, _ := strings.Cut(t.Name(), "[")
	full := t.PkgPath() + "." + name
	if slices.ContainsFunc(a.settings.ignoredEvents, func(pattern string) bool {
		named, _ := path.Match(pattern, t.String())
		located, _ := path.Match(pattern, full)

		return named || located
	}) {
		return nil
	}
	a.event(ctx, slog.LevelInfo, "event.dispatched: "+name, func(out *row) {
		out.Context = map[string]any{"event": full, "event_short": name}
		data := a.redact.value("data", plain(event))
		if encoded, err := json.Marshal(data); err == nil && len(encoded) <= maxEventData {
			out.Context["data"] = data
		}
	})

	return nil
}
