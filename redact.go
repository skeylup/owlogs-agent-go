package owlogs

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"strings"
)

const (
	mask              = "********"
	defaultRedactKeys = "password,secret,token,key,authorization,cookie,credit_card,two_factor"
)

// redactor hides the values whose key holds one of the patterns.
type redactor []string

func (p redactor) sensitive(key string) bool {
	key = strings.ToLower(key)
	for _, pattern := range p {
		if strings.Contains(key, strings.ToLower(pattern)) {
			return true
		}
	}

	return false
}

func (p redactor) value(key string, value any) any {
	if p.sensitive(key) {
		return mask
	}
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for name, item := range v {
			out[name] = p.value(name, item)
		}

		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = p.value("", item)
		}

		return out
	default:
		return v
	}
}

// query hides the sensitive parameters of a raw query string.
func (p redactor) query(raw string) string {
	if raw == "" {
		return ""
	}
	parts := strings.Split(raw, "&")
	for i, part := range parts {
		name, _, found := strings.Cut(part, "=")
		decoded, err := url.QueryUnescape(name)
		if err != nil {
			decoded = name
		}
		if found && p.sensitive(decoded) {
			parts[i] = name + "=" + mask
		}
	}

	return strings.Join(parts, "&")
}

// plain turns any value into what encoding/json decodes, so that the fields of
// structs are redacted too.
func plain(value any) (result any) {
	// Error and MarshalJSON are the application's code: a typed nil that
	// panics there must not panic the log call.
	defer func() {
		if recover() != nil {
			result = fmt.Sprintf("%T", value)
		}
	}()
	switch v := value.(type) {
	case nil, string, bool, int, int64, uint64:
		return v
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Sprint(v)
		}

		return v
	case error:
		return v.Error()
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprintf("%T", value)
	}
	var decoded any
	// Numbers stay as written: a float64 would round large IDs.
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	if decoder.Decode(&decoded) != nil {
		return fmt.Sprintf("%T", value)
	}

	return decoded
}
