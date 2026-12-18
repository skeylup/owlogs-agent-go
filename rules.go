package owlogs

import (
	"strings"
	"unicode/utf8"
)

// An interception rule says which value of a row (a JSON path in a column, a
// query parameter of the URL, or a fixed field such as the IP) is dropped,
// masked or partly kept before the row leaves the application. The server
// owns the rules of a workspace; the agent fetches them (rules_fetch.go) and
// applies them to every row it is about to send. This is a port of
// crates/owlogs-protocol/src/rules: rules_contract_test.go runs the cases of
// contract/rules.json, which every implementation must give the same result on.

// ruleTarget is where a rule looks.
type ruleTarget uint8

const (
	// targetJSON is every JSON column but the URL.
	targetJSON ruleTarget = iota + 1
	targetContext
	targetExtra
	targetRequestInput
	targetJobProps
	targetMeasures
	targetBreadcrumbs
	// targetURI is a query parameter of the URL (the path names it, * is all).
	targetURI
	targetIP
	targetUserID
	targetUserAgent
)

var ruleTargets = map[string]ruleTarget{
	"json": targetJSON, "context": targetContext, "extra": targetExtra,
	"request_input": targetRequestInput, "job_props": targetJobProps,
	"measures": targetMeasures, "breadcrumbs": targetBreadcrumbs, "uri": targetURI,
	"ip": targetIP, "user_id": targetUserID, "user_agent": targetUserAgent,
}

// needsPath tells the targets that name a JSON path (or, for the URL, a
// parameter); the fixed fields have none.
func (t ruleTarget) needsPath() bool {
	return t != targetIP && t != targetUserID && t != targetUserAgent
}

// ruleAction is what a matching value becomes.
type ruleAction uint8

const (
	// actionDrop removes the value.
	actionDrop ruleAction = iota + 1
	// actionMask replaces it with ********.
	actionMask
	// actionHash is applied by the server only: an agent never holds the key,
	// and masking would destroy the value before the server can pseudonymise
	// it. newRuleSet leaves these rules out.
	actionHash
	// actionPartial keeps the domain of an email, the network of an IP, the
	// ends of any other text.
	actionPartial
)

var ruleActions = map[string]ruleAction{
	"drop": actionDrop, "mask": actionMask, "hash": actionHash, "partial": actionPartial,
}

type segmentKind uint8

const (
	segKey segmentKind = iota
	// segAny is * : any key of one level.
	segAny
	// segDeep is ** : zero or more levels.
	segDeep
)

// segment is one step of a path.
type segment struct {
	kind segmentKind
	// key is lowercase: keys are compared without case.
	key string
}

// maxPathLen is the longest path a rule may hold, in characters.
const maxPathLen = 255

// parsePath reads `user.email`, `*.email`, `**.password`, `items.*.iban`: keys
// separated by dots, arrays crossed without a step. False for a path that is
// empty, too long, holds an empty key or a key that mixes * with letters, ends
// with ** or holds more than one.
func parsePath(path string) ([]segment, bool) {
	path = strings.TrimSpace(path)
	if path == "" || utf8.RuneCountInString(path) > maxPathLen {
		return nil, false
	}
	parts := strings.Split(path, ".")
	segments := make([]segment, 0, len(parts))
	deep := 0
	for _, part := range parts {
		switch part = strings.TrimSpace(part); {
		case part == "*":
			segments = append(segments, segment{kind: segAny})
		case part == "**":
			// Each ** multiplies the walk by the depth of the document: one
			// keeps it linear.
			if deep++; deep > 1 {
				return nil, false
			}
			segments = append(segments, segment{kind: segDeep})
		case part == "" || strings.Contains(part, "*"):
			return nil, false
		default:
			segments = append(segments, segment{kind: segKey, key: strings.ToLower(part)})
		}
	}
	if segments[len(segments)-1].kind == segDeep {
		return nil, false
	}

	return segments, true
}

// matches tells whether the key of an entry is the one the segment names.
func (s segment) matches(name string) bool {
	return s.kind == segAny || (s.kind == segKey && sameKey(name, s.key))
}

// sameKey tells whether a key of the document is key (already lowercase),
// without allocating for ASCII.
func sameKey(name, key string) bool {
	for i := 0; i < len(name); i++ {
		if name[i] >= utf8.RuneSelf {
			return strings.ToLower(name) == key
		}
	}
	if len(name) != len(key) {
		return false
	}
	for i := 0; i < len(name); i++ {
		if lowerASCII(name[i]) != lowerASCII(key[i]) {
			return false
		}
	}

	return true
}

func lowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + 'a' - 'A'
	}

	return b
}

// rule is one interception rule, ready to apply.
type rule struct {
	target ruleTarget
	path   []segment
	action ruleAction
}

// wireRule is a rule as the server sends it (GET /api/owlogs/rules).
type wireRule struct {
	Target string  `json:"target"`
	Path   *string `json:"path"`
	Action string  `json:"action"`
}

// compile is false for a rule that does not parse (unknown target or action,
// missing or bad path): it is skipped, never fatal.
func (w wireRule) compile() (rule, bool) {
	target, ok := ruleTargets[w.Target]
	if !ok {
		return rule{}, false
	}
	action, ok := ruleActions[w.Action]
	if !ok {
		return rule{}, false
	}
	var path []segment
	if target.needsPath() {
		if w.Path == nil {
			return rule{}, false
		}
		if path, ok = parsePath(*w.Path); !ok {
			return rule{}, false
		}
	}

	return rule{target: target, path: path, action: action}, true
}

// namesParameter tells, for the URL, whether a query parameter is the one the
// rule names.
func (r rule) namesParameter(name string) bool {
	return len(r.path) == 1 && r.path[0].matches(name)
}

// reach is the set of row fields the rules can change.
type reach uint16

const (
	reachContext reach = 1 << iota
	reachExtra
	reachRequestInput
	reachJobProps
	reachMeasures
	reachBreadcrumbs
	reachURI
	reachIP
	reachUserID
	reachUserAgent
)

// measureKeys are the keys of a measure: a path whose first step names
// another key never reaches the measures.
var measureKeys = []string{"label", "duration_ms", "meta"}

// reachOf is what a rule can change.
func (r rule) reachOf() reach {
	switch r.target {
	case targetContext:
		return reachContext
	case targetExtra:
		return reachExtra
	case targetRequestInput:
		return reachRequestInput
	case targetJobProps:
		return reachJobProps
	case targetMeasures:
		if r.reachesMeasures() {
			return reachMeasures
		}

		return 0
	case targetBreadcrumbs:
		return reachBreadcrumbs
	case targetJSON:
		columns := reachContext | reachExtra | reachRequestInput | reachJobProps | reachBreadcrumbs
		if r.reachesMeasures() {
			columns |= reachMeasures
		}

		return columns
	case targetURI:
		return reachURI
	case targetIP:
		return reachIP
	case targetUserID:
		// It also hides extra.user.id.
		return reachUserID | reachExtra
	default:
		return reachUserAgent
	}
}

// reachesMeasures tells whether the path can match inside a list of measures.
func (r rule) reachesMeasures() bool {
	first := r.path[0]
	if first.kind != segKey {
		return true
	}
	for _, key := range measureKeys {
		if first.key == key {
			return true
		}
	}

	return false
}

// ruleSet is the rules of a workspace, ready to apply to rows. It is
// immutable once built: it is swapped whole, never changed.
type ruleSet struct {
	rules []rule
	// reach is what the rules can change.
	reach reach
}

// newRuleSet compiles rules received as text. The ones that do not parse are
// skipped, and so are the hash ones (the server applies them), counted in
// skipped as well.
func newRuleSet(wire []wireRule) (set *ruleSet, skipped int) {
	set = &ruleSet{}
	for _, w := range wire {
		compiled, ok := w.compile()
		if !ok || compiled.action == actionHash {
			skipped++

			continue
		}
		set.rules = append(set.rules, compiled)
		set.reach |= compiled.reachOf()
	}

	return set, skipped
}

func (s *ruleSet) empty() bool { return s == nil || len(s.rules) == 0 }

func (s *ruleSet) reaches(what reach) bool { return s.reach&what != 0 }
