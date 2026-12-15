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
	user    string
}

type requestMiddleware struct{ agent *agent }

// Handle keeps the request at hand for the rows logged while serving it, and
// logs the responses that failed.
func (m *requestMiddleware) Handle(r *web.Request, next web.Next) *web.Response {
	started := time.Now()
	state := &requestState{request: r, span: newSpanID()}
	ctx := context.WithValue(r.Context(), requestKey{}, state)
	ctx = log.WithHidden(ctx, hiddenTrace, traceID(r.ID()))
	ctx = log.WithHidden(ctx, hiddenSpan, state.span)

	scoped := r.WithContext(ctx)
	res := next(scoped)

	status := http.StatusOK
	if res != nil {
		status = cmp.Or(res.Status, http.StatusOK)
	}
	if status >= m.agent.settings.httpMinStatus && !m.agent.ignored(r.URL.Path) {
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

// routeMiddleware runs after routing, when the route is known.
type routeMiddleware struct{}

func (routeMiddleware) Handle(r *web.Request, next web.Next) *web.Response {
	if state, ok := r.Context().Value(requestKey{}).(*requestState); ok {
		state.route = r.Route()
		res := next(r)
		state.user = userID(r.Context())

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
	out.UserID = cmp.Or(userID(ctx), state.user)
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
