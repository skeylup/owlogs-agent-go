package owlogs

import (
	"cmp"
	"errors"
	"log/slog"
	"net/http"

	"go.laravel.com/web"
)

const (
	// maxValidationFields caps the fields listed in fields and errors.
	maxValidationFields = 50
	// maxMessagesPerField caps the messages kept per field.
	maxMessagesPerField = 2
	// maxValidationMessage caps a message, in characters.
	maxValidationMessage = 200
)

// validationFailed logs `validation.failed: <METHOD> <path>` for a form or a
// request refused by validation, whether it answers 422 JSON or redirects
// back: the field names, a few redacted messages and counters, never the
// submitted values. It is a web.Errors Respond hook: it leaves the response
// as it is.
func (a *agent) validationFailed(r *web.Request, _ *web.Response, err error) *web.Response {
	invalid, ok := errors.AsType[*web.InputError](err)
	if !ok || r == nil || a.ignored(r.URL.Path) {
		return nil
	}
	state, _ := r.Context().Value(requestKey{}).(*requestState)
	if state != nil {
		// The middleware's http.response line would say the same, without fields.
		state.validation.Store(true)
	}

	values := a.validationContext(r, state, invalid)
	a.event(r.Context(), slog.LevelWarn, "validation.failed: "+r.Method+" "+r.URL.Path, func(out *row) {
		out.Context = values
		// Each submit counts (rage submits): never merged with the previous one.
		out.distinct = true
	})

	return nil
}

func (a *agent) validationContext(r *web.Request, state *requestState, invalid *web.InputError) map[string]any {
	fields := make([]string, 0, min(len(invalid.Fields), maxValidationFields))
	messages := map[string]any{}
	count := 0
	for _, field := range invalid.Fields {
		count += len(field.Messages)
		if len(fields) == maxValidationFields {
			continue
		}
		fields = append(fields, field.Field)
		kept := make([]any, 0, maxMessagesPerField)
		for _, message := range field.Messages[:min(len(field.Messages), maxMessagesPerField)] {
			kept = append(kept, message)
		}
		messages[field.Field] = kept
	}

	values := map[string]any{
		"status":          http.StatusUnprocessableEntity,
		"method":          r.Method,
		"path":            r.URL.Path,
		"source":          "http",
		"fields":          fields,
		"error_count":     count,
		"error_bag":       cmp.Or(invalid.Bag, "default"),
		"exception_class": "web.InputError",
	}
	if state != nil && state.route.Name != "" {
		values["route"] = state.route.Name
	}
	if a.settings.validationMessages {
		values["errors"] = truncateMessages(a.redact.value("", messages))
	}

	return values
}

// truncateMessages cuts each message after redaction, so a cut never splits
// a secret.
func truncateMessages(value any) any {
	fields, ok := value.(map[string]any)
	if !ok {
		return value
	}
	for name, messages := range fields {
		list, ok := messages.([]any)
		if !ok {
			continue
		}
		for index, message := range list {
			if text, ok := message.(string); ok {
				list[index] = cutChars(text, maxValidationMessage)
			}
		}
		fields[name] = list
	}

	return fields
}

// cutChars keeps at most limit characters.
func cutChars(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}

	return string(runes[:limit])
}
