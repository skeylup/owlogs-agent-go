package owlogs

import (
	"encoding/json"
	"errors"
	"fmt"
)

// Applies a ruleSet to a row. Port of rules/apply.rs.

// ruleFields are the fields of a row the rules can change. A JSON column is
// what encoding/json decodes: nil, bool, a number, a string, a
// map[string]any or a []any. nil means absent, for the fixed fields as well.
type ruleFields struct {
	Context, Extra, RequestInput, JobProps, Measures, Breadcrumbs any
	URI, IP, UserAgent                                            *string
	UserID                                                        any
}

func (f *ruleFields) jsonColumns() [6]*any {
	return [6]*any{&f.Context, &f.Extra, &f.RequestInput, &f.JobProps, &f.Measures, &f.Breadcrumbs}
}

// apply runs every rule, in order, on f. It changes the maps and slices of its
// JSON columns in place: hand it a copy of what must not change.
func (s *ruleSet) apply(f *ruleFields) {
	for _, r := range s.rules {
		applyRule(r, f)
	}
}

// idKey is the user's id in extra.user: where agents send it when their
// middleware ran too early.
var idKey = segment{kind: segKey, key: "id"}

func applyRule(r rule, f *ruleFields) {
	change := ruleChange{action: r.action}
	switch r.target {
	case targetJSON:
		for _, column := range f.jsonColumns() {
			*column = change.path(*column, r.path)
		}
	case targetContext:
		f.Context = change.path(f.Context, r.path)
	case targetExtra:
		f.Extra = change.path(f.Extra, r.path)
	case targetRequestInput:
		f.RequestInput = change.path(f.RequestInput, r.path)
	case targetJobProps:
		f.JobProps = change.path(f.JobProps, r.path)
	case targetMeasures:
		f.Measures = change.path(f.Measures, r.path)
	case targetBreadcrumbs:
		f.Breadcrumbs = change.path(f.Breadcrumbs, r.path)
	case targetURI:
		if f.URI == nil {
			return
		}
		// The value is read as the application reads it, so ada%40x.io is
		// hidden as ada@x.io is in a JSON column.
		rewritten, changed := rewriteQuery(*f.URI, func(name, value string) (paramOp, string) {
			if !r.namesParameter(name) {
				return paramKeep, ""
			}
			next, kept := change.value(percentDecode(value))
			if !kept {
				return paramDrop, ""
			}

			return paramSet, percentEncode(textOf(next))
		})
		if changed {
			f.URI = &rewritten
		}
	case targetIP:
		if f.IP == nil {
			return
		}
		ip := *f.IP
		f.IP = nil
		if r.action == actionPartial && !isHiddenText(ip) {
			network := truncateIP(ip)
			f.IP = &network

			return
		}
		if next, kept := change.value(ip); kept {
			text := textOf(next)
			f.IP = &text
		}
	case targetUserID:
		if f.UserID != nil {
			f.UserID, _ = change.value(f.UserID)
		}
		if extra, ok := f.Extra.(map[string]any); ok {
			if user, ok := extra["user"].(map[string]any); ok {
				change.entries(user, idKey)
			}
		}
	case targetUserAgent:
		if f.UserAgent == nil {
			return
		}
		agent := *f.UserAgent
		f.UserAgent = nil
		if next, kept := change.value(agent); kept {
			text := textOf(next)
			f.UserAgent = &text
		}
	}
}

// ruleChange is one rule's action, ready to run on the values its path reaches.
type ruleChange struct {
	action ruleAction
}

// value is what a value becomes, false to drop it. A value already hidden
// (masked, or hashed by the server) is kept as it is by partial, so
// overlapping rules never hide a value twice.
func (c ruleChange) value(value any) (any, bool) {
	switch c.action {
	case actionDrop:
		return nil, false
	case actionMask:
		return mask, true
	case actionPartial:
		if text, ok := value.(string); ok && isHiddenText(text) {
			return value, true
		}

		return partial(value), true
	default:
		// Hash: the server's.
		return value, true
	}
}

// entries changes (or removes) the entries of m that seg names.
func (c ruleChange) entries(m map[string]any, seg segment) {
	if c.action == actionDrop {
		for name := range m {
			if seg.matches(name) {
				delete(m, name)
			}
		}

		return
	}
	for name, item := range m {
		if !seg.matches(name) {
			continue
		}
		if next, kept := c.value(item); kept {
			m[name] = next
		}
	}
}

// path walks path from value; arrays are crossed without a step, and a last *
// reaches the plain values of an array too (emails.* on ["a@x.io", "b@y.io"]).
// It returns the value to keep in its place: a slice may be shorter.
func (c ruleChange) path(value any, path []segment) any {
	if len(path) == 0 {
		return value
	}
	first, rest := path[0], path[1:]
	if items, ok := value.([]any); ok {
		if first.kind == segAny && len(rest) == 0 {
			return c.items(items, path)
		}
		for i, item := range items {
			items[i] = c.path(item, path)
		}

		return items
	}
	if first.kind == segDeep {
		// ** is zero or more levels: the rest here, and the whole path in every
		// child. A path holds one ** at most, so each value is reached once.
		value = c.path(value, rest)
		if object, ok := value.(map[string]any); ok {
			for name, child := range object {
				object[name] = c.path(child, path)
			}
		}

		return value
	}
	object, ok := value.(map[string]any)
	if !ok {
		return value
	}
	if len(rest) == 0 {
		c.entries(object, first)

		return object
	}
	for name, child := range object {
		if first.matches(name) {
			object[name] = c.path(child, rest)
		}
	}

	return object
}

// items handles a last * on an array: its plain values change, its objects and
// arrays are crossed.
func (c ruleChange) items(items []any, path []segment) []any {
	if c.action == actionDrop {
		kept := items[:0]
		for _, item := range items {
			if isContainer(item) {
				kept = append(kept, item)
			}
		}
		clear(items[len(kept):])
		items = kept
	}
	for i, item := range items {
		if isContainer(item) {
			items[i] = c.path(item, path)
		} else if next, ok := c.value(item); ok {
			items[i] = next
		}
	}

	return items
}

func isContainer(value any) bool {
	switch value.(type) {
	case map[string]any, []any:
		return true
	}

	return false
}

// maxRuleDepth bounds the documents the rules walk: a value that holds itself
// is a row that cannot be encoded either.
const maxRuleDepth = 1000

var errRuleUnreadable = errors.New("a value the interception rules cannot read (too deep, or not JSON)")

// cloneJSON copies a JSON value, so that the rules change the copy: the row
// stays as it was logged. What encoding/json would not decode as is (a typed
// slice or map, a struct) becomes what it would decode to.
func cloneJSON(value any, depth int) (any, bool) {
	if depth > maxRuleDepth {
		return nil, false
	}
	switch v := value.(type) {
	case nil, bool, string, json.Number, float64, float32, int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64, uintptr:
		return v, true
	case map[string]any:
		out := make(map[string]any, len(v))
		for name, item := range v {
			copied, ok := cloneJSON(item, depth+1)
			if !ok {
				return nil, false
			}
			out[name] = copied
		}

		return out, true
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			copied, ok := cloneJSON(item, depth+1)
			if !ok {
				return nil, false
			}
			out[i] = copied
		}

		return out, true
	default:
		// Anything that needs encoding/json to become what it would decode to.
		normal := plain(v)
		if name, gaveUp := normal.(string); gaveUp && name == fmt.Sprintf("%T", v) {
			// plain gave up on it (a channel, a value that holds itself).
			return nil, false
		}

		return cloneJSON(normal, depth+1)
	}
}

// shippedRow is a row as it leaves the agent when rules apply to it: the
// columns the rules can change replace the row's own (the shallowest field
// wins for encoding/json).
type shippedRow struct {
	row
	Context  any `json:"context,omitempty"`
	Measures any `json:"measures,omitempty"`
}

// sendable is the row as it must be sent: the row itself when no rule can
// change it, else a copy with the rules applied. An error means the row must
// not be sent as it is.
func (s *ruleSet) sendable(r *row) (result any, err error) {
	const covered = reachContext | reachMeasures | reachURI | reachIP | reachUserID | reachUserAgent
	if s.empty() || !s.reaches(covered) {
		return r, nil
	}
	// A rule that panics must not take the application down, nor let a row go
	// unhidden.
	defer func() {
		if recovered := recover(); recovered != nil {
			result, err = nil, fmt.Errorf("the interception rules failed: %v", recovered)
		}
	}()

	var f ruleFields
	if s.reaches(reachContext) && len(r.Context) > 0 {
		copied, ok := cloneJSON(r.Context, 0)
		if !ok {
			return nil, errRuleUnreadable
		}
		f.Context = copied
	}
	if s.reaches(reachMeasures) && len(r.Measures) > 0 {
		list, ok := measuresJSON(r.Measures)
		if !ok {
			return nil, errRuleUnreadable
		}
		f.Measures = list
	}
	if s.reaches(reachURI) && r.URI != "" {
		f.URI = &r.URI
	}
	if s.reaches(reachIP) && r.IP != "" {
		f.IP = &r.IP
	}
	if s.reaches(reachUserAgent) && r.UserAgent != "" {
		f.UserAgent = &r.UserAgent
	}
	if s.reaches(reachUserID) && r.UserID != "" {
		f.UserID = r.UserID
	}
	s.apply(&f)

	out := &shippedRow{row: *r}
	switch {
	case s.reaches(reachContext):
		out.Context = nonEmpty(f.Context)
	case len(r.Context) > 0:
		out.Context = r.Context
	}
	switch {
	case s.reaches(reachMeasures):
		out.Measures = nonEmpty(f.Measures)
	case len(r.Measures) > 0:
		out.Measures = r.Measures
	}
	if s.reaches(reachURI) {
		out.URI = cut(orEmpty(f.URI), maxURI)
	}
	if s.reaches(reachIP) {
		out.IP = cut(orEmpty(f.IP), maxIP)
	}
	if s.reaches(reachUserAgent) {
		out.UserAgent = cut(orEmpty(f.UserAgent), maxUserAgent)
	}
	if s.reaches(reachUserID) {
		out.UserID = ""
		if f.UserID != nil {
			out.UserID = textOf(f.UserID)
		}
	}

	return out, nil
}

// The sizes of the columns the rules rewrite (limits.json): a rule may lengthen
// a value (an empty parameter becomes ********).
const (
	maxURI       = 2048
	maxIP        = 45
	maxUserAgent = 512
)

func orEmpty(value *string) string {
	if value == nil {
		return ""
	}

	return *value
}

// nonEmpty is nil for an empty object or list, which a row leaves out.
func nonEmpty(value any) any {
	switch v := value.(type) {
	case map[string]any:
		if len(v) == 0 {
			return nil
		}
	case []any:
		if len(v) == 0 {
			return nil
		}
	}

	return value
}

// measuresJSON is the measures as encoding/json would decode what the row
// encodes: a list of {label, duration_ms, meta}.
func measuresJSON(measures []measure) ([]any, bool) {
	list := make([]any, len(measures))
	for i, entry := range measures {
		var meta any
		if entry.Meta != nil {
			copied, ok := cloneJSON(entry.Meta, 0)
			if !ok {
				return nil, false
			}
			meta = copied
		}
		list[i] = map[string]any{"label": entry.Label, "duration_ms": entry.DurationMS, "meta": meta}
	}

	return list, true
}
