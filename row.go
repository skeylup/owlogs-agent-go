package owlogs

import (
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// row is one log entry of the ingest API.
type row struct {
	Message         string         `json:"message"`
	Level           int            `json:"level"`
	LevelName       string         `json:"level_name"`
	LoggedAt        string         `json:"logged_at"`
	Count           int            `json:"count"`
	FirstAt         string         `json:"first_at,omitempty"`
	LastAt          string         `json:"last_at,omitempty"`
	TraceID         string         `json:"trace_id,omitempty"`
	SpanID          string         `json:"span_id,omitempty"`
	ParentSpanID    string         `json:"parent_span_id,omitempty"`
	Origin          string         `json:"origin,omitempty"`
	Channel         string         `json:"channel,omitempty"`
	Stacktrace      string         `json:"stacktrace,omitempty"`
	CallerFile      string         `json:"caller_file,omitempty"`
	CallerLine      int            `json:"caller_line,omitempty"`
	CallerMethod    string         `json:"caller_method,omitempty"`
	URI             string         `json:"uri,omitempty"`
	HTTPMethod      string         `json:"http_method,omitempty"`
	RouteName       string         `json:"route_name,omitempty"`
	RouteAction     string         `json:"route_action,omitempty"`
	IP              string         `json:"ip,omitempty"`
	UserAgent       string         `json:"user_agent,omitempty"`
	UserID          string         `json:"user_id,omitempty"`
	AppName         string         `json:"app_name,omitempty"`
	AppEnv          string         `json:"app_env,omitempty"`
	AppURL          string         `json:"app_url,omitempty"`
	GitSHA          string         `json:"git_sha,omitempty"`
	JobClass        string         `json:"job_class,omitempty"`
	JobAttempt      int            `json:"job_attempt,omitempty"`
	QueueName       string         `json:"queue_name,omitempty"`
	ConnectionName  string         `json:"connection_name,omitempty"`
	DurationMS      int64          `json:"duration_ms,omitempty"`
	Context         map[string]any `json:"context,omitempty"`
	Runtime         string         `json:"runtime"`
	Frames          []frame        `json:"frames,omitempty"`
	SuppressedCount int            `json:"suppressed_count,omitempty"`
	Measures        []measure      `json:"measures,omitempty"`
	// unit is the unit of work the row was logged in, or nil.
	unit *unit
	// taken rows no longer change: they are in a batch being sent, or were in
	// one the server may have stored.
	taken bool
	// maybeStored rows were sent without the server saying it refused them.
	maybeStored bool
	// lost is how many rows a dropped-rows notice stands for.
	lost int
	// distinct rows are never merged with an identical one (validation.failed).
	distinct bool
}

type frame struct {
	File     string `json:"file"`
	Line     int    `json:"line"`
	Function string `json:"function"`
	InApp    bool   `json:"in_app"`
}

const timeLayout = "2006-01-02 15:04:05.000"

func stamp(t time.Time) string {
	if t.IsZero() {
		t = time.Now()
	}

	return t.UTC().Format(timeLayout)
}

// fit cuts every text column to the size the server stores (limits.json).
func (r *row) fit() {
	for _, column := range []struct {
		value *string
		max   int
	}{
		{&r.TraceID, 26}, {&r.SpanID, 26}, {&r.ParentSpanID, 26}, {&r.Origin, 16},
		{&r.Channel, 64}, {&r.CallerFile, 512}, {&r.CallerMethod, 255}, {&r.URI, 2048},
		{&r.HTTPMethod, 8}, {&r.RouteName, 255}, {&r.RouteAction, 512}, {&r.IP, 45},
		{&r.UserAgent, 512}, {&r.AppName, 128}, {&r.AppEnv, 32}, {&r.AppURL, 512},
		{&r.GitSHA, 16}, {&r.JobClass, 512}, {&r.QueueName, 128}, {&r.ConnectionName, 64},
		{&r.LevelName, 16},
	} {
		*column.value = cut(*column.value, column.max)
	}
}

// cut keeps at most limit bytes without splitting a character.
func cut(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}

	return text[:limit]
}

// fingerprint groups the rows that repeat within one buffer.
func (r *row) fingerprint() string {
	return strings.Join([]string{
		r.LevelName, r.CallerFile, strconv.Itoa(r.CallerLine), r.Message, r.UserID, r.TraceID, r.SpanID,
		r.QueueName, strconv.Itoa(r.JobAttempt),
	}, "\x00")
}
