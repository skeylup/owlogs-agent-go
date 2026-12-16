package owlogs

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"sync/atomic"
	"time"

	"go.laravel.com/auth"
	"go.laravel.com/log"
	"go.laravel.com/web"
)

const (
	// Hidden context values travel with the jobs a request dispatches.
	hiddenTrace = "owlogs.trace"
	hiddenSpan  = "owlogs.span"
	idLength    = 26
	spanBytes   = 8
)

type requestKey struct{}

type requestState struct {
	request *web.Request
	route   web.Route
	span    string
	// user holds a string. A goroutine of the request may read it while the
	// response is being finished.
	user atomic.Value
	// validation is set once the request logged validation.failed.
	validation atomic.Bool
}

type requestMiddleware struct{ agent *agent }

// Handle keeps the request at hand for the rows logged while serving it, and
// logs the responses that failed.
func (m *requestMiddleware) Handle(r *web.Request, next web.Next) *web.Response {
	started := time.Now()
	memory := m.agent.memoryAtStart()
	state := &requestState{request: r, span: newSpanID()}
	ctx := context.WithValue(r.Context(), requestKey{}, state)
	// With TracerProvider the request's span already has its execution.
	state.span = cmp.Or(executionSpan(ctx), state.span)
	ctx = log.WithHidden(ctx, hiddenTrace, traceID(r.ID()))
	ctx = log.WithHidden(ctx, hiddenSpan, state.span)
	work := newUnit("request", map[string]any{})
	ctx = context.WithValue(ctx, unitKey{}, work)

	scoped := r.WithContext(ctx)
	// Deferred before the memory's row, so that this row is there to carry
	// the measures.
	defer func() { m.agent.finishUnit(scoped.Context(), work, time.Since(started), nil) }()
	res := next(scoped)

	status := http.StatusOK
	if res != nil {
		status = cmp.Or(res.Status, http.StatusOK)
	}
	defer m.agent.memoryAtEnd(scoped.Context(), state, memory)
	if status >= m.agent.settings.httpMinStatus && !state.validation.Load() && !m.agent.ignored(r.URL.Path) {
		level := slog.LevelWarn
		if status >= http.StatusInternalServerError {
			level = slog.LevelError
		}
		m.agent.event(scoped.Context(), level, fmt.Sprintf("http.response: %d %s %s", status, r.Method, r.URL.Path), func(out *row) {
			out.DurationMS = time.Since(started).Milliseconds()
		})
	}

	return res
}

// routeMiddleware runs after routing, when the route is known. Its row puts
// every request in its workflow, whatever the request logs itself.
type routeMiddleware struct{ agent *agent }

func (m routeMiddleware) Handle(r *web.Request, next web.Next) *web.Response {
	if state, ok := r.Context().Value(requestKey{}).(*requestState); ok {
		state.route = r.Route()
		if m.agent.settings.logRoutes && !m.agent.ignored(r.URL.Path) {
			m.agent.event(r.Context(), slog.LevelInfo, "route.matched: "+r.Method+" "+r.URL.Path, nil)
		}
		res := next(r)
		state.user.Store(userID(r.Context()))

		return res
	}

	return next(r)
}

func (a *agent) ignored(requestPath string) bool {
	trimmed := strings.TrimPrefix(requestPath, "/")
	for _, pattern := range a.settings.ignoredPaths {
		if ok, _ := path.Match(strings.TrimPrefix(pattern, "/"), trimmed); ok {
			return true
		}
	}

	return false
}

// fromRequest fills the HTTP columns of a row logged while serving a request.
func (a *agent) fromRequest(ctx context.Context, state *requestState, out *row) {
	r := state.request
	out.Origin = "http"
	out.TraceID = traceID(r.ID())
	out.SpanID = state.span
	out.HTTPMethod = r.Method
	out.URI = r.Method + " " + r.URL.Path
	if query := a.redact.query(r.URL.RawQuery); query != "" {
		out.URI += "?" + query
	}
	out.RouteName = state.route.Name
	out.RouteAction = state.route.URI
	out.IP = r.IP()
	out.UserAgent = r.UserAgent()
	signedIn, _ := state.user.Load().(string)
	out.UserID = cmp.Or(userID(ctx), signedIn)
}

// userID is the signed-in user, or "" for a guest or an app without sessions.
func userID(ctx context.Context) (id string) {
	defer func() {
		if recover() != nil {
			id = ""
		}
	}()

	return auth.ID(ctx)
}

// traceID fits a request ID in the 26 characters of the column.
func traceID(requestID string) string {
	return cut(strings.ReplaceAll(requestID, "-", ""), idLength)
}

func newSpanID() string {
	bytes := make([]byte, spanBytes)
	// crypto/rand.Read never fails.
	_, _ = rand.Read(bytes)

	return hex.EncodeToString(bytes)
}
