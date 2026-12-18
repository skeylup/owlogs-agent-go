package owlogs

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"reflect"
	"strings"
	"testing"
)

// The interception rules of the shared contract: every implementation (the
// server, the PHP agent, the Rust client and this one) must give the same
// result on contract/rules.json. The file lives in the Owlogs monorepo; the
// tests skip in the published copy of this package.
const rulesContract = "../../crates/owlogs-protocol/contract/rules.json"

type ruleCase struct {
	Name     string         `json:"name"`
	Rules    []wireRule     `json:"rules"`
	Row      map[string]any `json:"row"`
	Expected map[string]any `json:"expected"`
}

func loadRuleCases(t *testing.T) []ruleCase {
	t.Helper()
	data, err := os.ReadFile(rulesContract)
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("skipped: " + rulesContract + " is missing (the contract lives in the owlogs-rust monorepo)")
	}
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Version int        `json:"version"`
		Cases   []ruleCase `json:"cases"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	if document.Version != 1 || len(document.Cases) == 0 {
		t.Fatalf("version %d with %d cases: the contract changed, this engine reads version 1", document.Version, len(document.Cases))
	}

	return document.Cases
}

func textField(value any) *string {
	if text, ok := value.(string); ok {
		return &text
	}

	return nil
}

func fieldsOf(row map[string]any) ruleFields {
	return ruleFields{
		Context: row["context"], Extra: row["extra"], RequestInput: row["request_input"],
		JobProps: row["job_props"], Measures: row["measures"], Breadcrumbs: row["breadcrumbs"],
		URI: textField(row["uri"]), IP: textField(row["ip"]), UserAgent: textField(row["user_agent"]),
		UserID: row["user_id"],
	}
}

// present keeps what a row holds: for the contract, null and missing are the
// same (a dropped ip, user_id or user_agent is null).
func present(fields map[string]any) map[string]any {
	out := map[string]any{}
	for name, value := range fields {
		if value != nil {
			out[name] = value
		}
	}

	return out
}

func (f ruleFields) asMap() map[string]any {
	fields := map[string]any{
		"context": f.Context, "extra": f.Extra, "request_input": f.RequestInput,
		"job_props": f.JobProps, "measures": f.Measures, "breadcrumbs": f.Breadcrumbs,
		"user_id": f.UserID,
	}
	for name, value := range map[string]*string{"uri": f.URI, "ip": f.IP, "user_agent": f.UserAgent} {
		if value != nil {
			fields[name] = *value
		}
	}

	return present(fields)
}

func TestTheRulesGiveTheResultOfTheContract(t *testing.T) {
	for _, c := range loadRuleCases(t) {
		t.Run(c.Name, func(t *testing.T) {
			set, _ := newRuleSet(c.Rules)
			fields := fieldsOf(c.Row)

			set.apply(&fields)

			if got, want := fields.asMap(), present(c.Expected); !reflect.DeepEqual(got, want) {
				t.Errorf("rules %v\n got %v\nwant %v", c.Rules, got, want)
			}
		})
	}
}

// The shipped row goes through the same engine: what the Go agent sends (the
// context, the URL, the ip, the user agent and the user id, as text) must read
// as the contract says.
func TestTheRowsTheAgentShipsFollowTheContractToo(t *testing.T) {
	for _, c := range loadRuleCases(t) {
		t.Run(c.Name, func(t *testing.T) {
			original := &row{Message: "m"}
			if context, ok := c.Row["context"].(map[string]any); ok {
				original.Context = context
			}
			for name, column := range map[string]*string{"uri": &original.URI, "ip": &original.IP, "user_agent": &original.UserAgent, "user_id": &original.UserID} {
				if text, ok := c.Row[name].(string); ok {
					*column = text
				}
			}
			if _, number := c.Row["user_id"].(float64); number {
				original.UserID = "42"
			}
			set, _ := newRuleSet(c.Rules)

			sent, err := set.sendable(original)
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(sent)
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if err := json.Unmarshal(encoded, &got); err != nil {
				t.Fatal(err)
			}

			for _, name := range []string{"context", "uri", "ip", "user_agent", "user_id"} {
				want := c.Expected[name]
				if number, _ := want.(float64); number != 0 && name == "user_id" {
					// The agent's user id is text: a number stays one in the contract only.
					continue
				}
				if !reflect.DeepEqual(unempty(got[name]), unempty(want)) {
					t.Errorf("%s = %v, want %v", name, got[name], want)
				}
			}
		})
	}
}

// unempty reads an empty object as an absent one: a row leaves an empty
// context out.
func unempty(value any) any {
	if object, ok := value.(map[string]any); ok && len(object) == 0 {
		return nil
	}

	return value
}

func rulesOf(t *testing.T, wire string) *ruleSet {
	t.Helper()
	var rules []wireRule
	if err := json.Unmarshal([]byte(wire), &rules); err != nil {
		t.Fatal(err)
	}
	set, _ := newRuleSet(rules)

	return set
}

func apply(t *testing.T, rules string, column map[string]any) map[string]any {
	t.Helper()
	fields := ruleFields{Context: column}
	rulesOf(t, rules).apply(&fields)
	out, _ := fields.Context.(map[string]any)

	return out
}

func decode(t *testing.T, text string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}

	return out
}

func TestAPathIsReadAsKeysAndWildcards(t *testing.T) {
	for path, want := range map[string][]segment{
		"User.*.Email": {{segKey, "user"}, {kind: segAny}, {segKey, "email"}},
		"**.iban":      {{kind: segDeep}, {segKey, "iban"}},
		" a . b ":      {{segKey, "a"}, {segKey, "b"}},
		"user.**.id":   {{segKey, "user"}, {kind: segDeep}, {segKey, "id"}},
		"É.É":          {{segKey, "é"}, {segKey, "é"}},
	} {
		if got, ok := parsePath(path); !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("parsePath(%q) = %v, %v; want %v", path, got, ok, want)
		}
	}
	for _, path := range []string{"", " ", "user..email", "user.**", "user.em*il", "**.**.email", "**.user.**.email", strings.Repeat("a", 256)} {
		if got, ok := parsePath(path); ok {
			t.Errorf("parsePath(%q) = %v, want it refused", path, got)
		}
	}
	if _, ok := parsePath(strings.Repeat("é", 255)); !ok {
		t.Error("255 characters (not bytes) are allowed")
	}
}

func TestARuleThatDoesNotParseIsSkippedAndHashIsLeftToTheServer(t *testing.T) {
	path := "a"
	for name, rule := range map[string]wireRule{
		"target": {"nowhere", &path, "mask"}, "action": {"context", &path, "explode"}, "no path": {"context", nil, "mask"},
		"case": {"Context", &path, "mask"}, "hash": {"context", &path, "hash"},
	} {
		if set, skipped := newRuleSet([]wireRule{rule}); len(set.rules) != 0 || skipped != 1 {
			t.Errorf("%s: %d rules kept, %d skipped", name, len(set.rules), skipped)
		}
	}
	// A fixed field has no path, and needs none.
	if set, skipped := newRuleSet([]wireRule{{"ip", nil, "partial"}, {"user_id", &path, "mask"}}); len(set.rules) != 2 || skipped != 0 {
		t.Errorf("%d rules kept, %d skipped", len(set.rules), skipped)
	}
}

func TestPartialKeepsTheShapeOfAValue(t *testing.T) {
	for value, want := range map[any]string{
		"ada@example.com":              "***@example.com",
		"a@b.co":                       "***@b.co",
		"a@b":                          "********",
		"@example.com":                 "@e***om",
		"ada@@example.com":             "ad***om",
		"ada @example.com":             "ad***om",
		"ada@example.":                 "ad***e.",
		"203.0.113.24":                 "203.0.113.0",
		"2001:db8:85a3:0:0:8a2e:370:1": "2001:db8:85a3::",
		"::ffff:1.2.3.4":               "0:0:0::",
		"::1":                          "0:0:0::",
		"01.2.3.4":                     "01***.4",
		"fe80::1%eth0":                 "fe***h0",
		"Ada Lovelace":                 "Ad***ce",
		"abcdef":                       "********",
		"abcdefg":                      "ab***fg",
		"héllo wörld":                  "hé***ld",
		"日本語のテキストです":                   "日本***です",
		"":                             "********",
		12345.0:                        "********",
		true:                           "********",
		nil:                            "********",
		json.Number("5"):               "********",
	} {
		if got := partial(value); got != want {
			t.Errorf("partial(%#v) = %q, want %q", value, got, want)
		}
	}
	if got := truncateIP(" 203.0.113.24 "); got != "203.0.113.0" {
		t.Errorf("truncateIP trims: %q", got)
	}
	if got := truncateIP("not an ip"); got != "********" {
		t.Errorf("truncateIP = %q", got)
	}
}

func TestAnEmailIsOneAtSignAndAnAddress(t *testing.T) {
	long := strings.Repeat("a", 242) + "@example.com"
	for text, want := range map[string]bool{
		"ada@example.com": true, "a@b.c": true, "a@b..c": true, "a@.com": false, "a@b.": false, "@b.c": false,
		"a@b": false, "a b@c.d": false, "a@b.c\u00a0": false, "a@b@c.d": false, "no at": false,
		long: true, long + "x": false,
	} {
		if got := isEmail(text); got != want {
			t.Errorf("isEmail(%q) = %v", text, got)
		}
	}
}

func TestAValueIsHiddenOnlyOnce(t *testing.T) {
	hashed := "h:" + strings.Repeat("0aF", 10) + "ab"
	for text, want := range map[string]bool{
		"********": true, hashed: true, "h:" + strings.Repeat("a", 31): false, "h:" + strings.Repeat("g", 32): false,
		"x:" + strings.Repeat("a", 32): false, "": false,
	} {
		if got := isHiddenText(text); got != want {
			t.Errorf("isHiddenText(%q) = %v", text, got)
		}
	}
	got := apply(t, `[{"target":"context","path":"a","action":"partial"}]`, map[string]any{"a": hashed, "b": hashed})
	if got["a"] != hashed || got["b"] != hashed {
		t.Errorf("context = %v", got)
	}
}

func TestAKeyIsComparedWithoutCase(t *testing.T) {
	for _, c := range []struct {
		name, key string
		same      bool
	}{
		{"Email", "email", true}, {"EMAIL", "email", true}, {"emails", "email", false}, {"email", "emai", false},
		{"ÉMAIL", "émail", true}, {"École", "école", true}, {"e", "é", false}, {"", "", true},
	} {
		if got := sameKey(c.name, c.key); got != c.same {
			t.Errorf("sameKey(%q, %q) = %v", c.name, c.key, got)
		}
	}
}

func TestUrlParametersAreReadDecodedAndWrittenEncoded(t *testing.T) {
	set := func(rules string) func(uri string) string {
		compiled := rulesOf(t, rules)

		return func(uri string) string {
			fields := ruleFields{URI: &uri}
			compiled.apply(&fields)

			return *fields.URI
		}
	}
	for _, c := range []struct{ rules, uri, want string }{
		// The name is decoded before it is compared: pass%77ord is password.
		{`[{"target":"uri","path":"password","action":"mask"}]`, "/a?pass%77ord=1&x=2", "/a?pass%77ord=********&x=2"},
		{`[{"target":"uri","path":"PASSWORD","action":"drop"}]`, "/a?Password=1&x=2", "/a?x=2"},
		// A parameter without a value is named too.
		{`[{"target":"uri","path":"flag","action":"mask"}]`, "/a?flag&x", "/a?flag=********&x"},
		// Everything dropped leaves no ? or #.
		{`[{"target":"uri","path":"*","action":"drop"}]`, "/a?x=1&y=2#z=3", "/a"},
		{`[{"target":"uri","path":"x","action":"drop"}]`, "/a?x=1#top", "/a#top"},
		// A fragment that is not a list of parameters is left alone.
		{`[{"target":"uri","path":"top","action":"mask"}]`, "/a?x=1#top", "/a?x=1#top"},
		{`[{"target":"uri","path":"x","action":"mask"}]`, "/a#x=1", "/a#x=********"},
		// Values are decoded (+ is a space, %XX a byte) before partial, encoded after.
		{`[{"target":"uri","path":"email","action":"partial"}]`, "/a?email=ada%40example.com", "/a?email=***@example.com"},
		{`[{"target":"uri","path":"name","action":"partial"}]`, "/a?name=%C3%89lodie+Martin", "/a?name=%C3%89l***in"},
		{`[{"target":"uri","path":"name","action":"partial"}]`, "/a?name=%FF%FEabcdefgh", "/a?name=%25F***gh"},
		// Two names for the same parameter are both found; the path of the URL is never touched.
		{`[{"target":"uri","path":"a","action":"mask"}]`, "GET /a/b?a=1&A=2", "GET /a/b?a=********&A=********"},
		// A path with more than one step names no parameter.
		{`[{"target":"uri","path":"a.b","action":"mask"}]`, "/x?a=1", "/x?a=1"},
	} {
		if got := set(c.rules)(c.uri); got != c.want {
			t.Errorf("%s on %q = %q, want %q", c.rules, c.uri, got, c.want)
		}
	}
}

func TestTheUserIdAlsoHidesTheUserOfExtra(t *testing.T) {
	user := func(id any) *ruleFields {
		return &ruleFields{UserID: id, Extra: map[string]any{"user": map[string]any{"id": 7.0, "ID2": 1.0, "Name": "Ada"}}}
	}
	fields := user("42")
	rulesOf(t, `[{"target":"user_id","action":"partial"}]`).apply(fields)
	// A number is not text: partial hides it whole.
	if inner := fields.Extra.(map[string]any)["user"].(map[string]any); inner["id"] != "********" || inner["ID2"] != 1.0 || inner["Name"] != "Ada" {
		t.Errorf("extra.user = %v", inner)
	}
	if fields.UserID != "********" {
		t.Errorf("user_id = %v", fields.UserID)
	}
	fields = user(nil)
	rulesOf(t, `[{"target":"user_id","action":"drop"}]`).apply(fields)
	if _, kept := fields.Extra.(map[string]any)["user"].(map[string]any)["id"]; kept || fields.UserID != nil {
		t.Errorf("extra.user = %v, user_id = %v", fields.Extra, fields.UserID)
	}
}

func TestPathsReachWhatTheyNameAndNothingElse(t *testing.T) {
	document := `{"a":{"b":[{"c":"x","d":"y"},{"c":"z"}],"c":"top-b"},"c":"top","list":["p",{"c":"q"},["r",{"c":"s"}]]}`
	for _, c := range []struct{ rule, want string }{
		{"c", `{"a":{"b":[{"c":"x","d":"y"},{"c":"z"}],"c":"top-b"},"c":"********","list":["p",{"c":"q"},["r",{"c":"s"}]]}`},
		{"a.c", `{"a":{"b":[{"c":"x","d":"y"},{"c":"z"}],"c":"********"},"c":"top","list":["p",{"c":"q"},["r",{"c":"s"}]]}`},
		{"a.b.c", `{"a":{"b":[{"c":"********","d":"y"},{"c":"********"}],"c":"top-b"},"c":"top","list":["p",{"c":"q"},["r",{"c":"s"}]]}`},
		{"**.c", `{"a":{"b":[{"c":"********","d":"y"},{"c":"********"}],"c":"********"},"c":"********","list":["p",{"c":"********"},["r",{"c":"********"}]]}`},
		{"a.**.c", `{"a":{"b":[{"c":"********","d":"y"},{"c":"********"}],"c":"********"},"c":"top","list":["p",{"c":"q"},["r",{"c":"s"}]]}`},
		{"a.*.c", `{"a":{"b":[{"c":"********","d":"y"},{"c":"********"}],"c":"top-b"},"c":"top","list":["p",{"c":"q"},["r",{"c":"s"}]]}`},
		{"list.*", `{"a":{"b":[{"c":"x","d":"y"},{"c":"z"}],"c":"top-b"},"c":"top","list":["********",{"c":"********"},["********",{"c":"********"}]]}`},
		{"list.c", `{"a":{"b":[{"c":"x","d":"y"},{"c":"z"}],"c":"top-b"},"c":"top","list":["p",{"c":"********"},["r",{"c":"********"}]]}`},
		{"nothing.c", document},
		{"c.d", document},
	} {
		got := apply(t, `[{"target":"context","path":"`+c.rule+`","action":"mask"}]`, decode(t, document))
		if !reflect.DeepEqual(got, decode(t, c.want)) {
			t.Errorf("%s:\n got %v\nwant %v", c.rule, got, decode(t, c.want))
		}
	}
	dropped := apply(t, `[{"target":"context","path":"list.*","action":"drop"}]`, decode(t, document))
	if want := decode(t, `{"a":{"b":[{"c":"x","d":"y"},{"c":"z"}],"c":"top-b"},"c":"top","list":[{},[{}]]}`); !reflect.DeepEqual(dropped, want) {
		t.Errorf("dropped:\n got %v\nwant %v", dropped, want)
	}
}

func TestRulesRunInOrder(t *testing.T) {
	got := apply(t, `[{"target":"context","path":"a","action":"partial"},{"target":"context","path":"a","action":"mask"},{"target":"context","path":"b","action":"drop"},{"target":"context","path":"b","action":"mask"}]`,
		map[string]any{"a": "ada@example.com", "b": "x"})
	if !reflect.DeepEqual(got, map[string]any{"a": "********"}) {
		t.Errorf("context = %v", got)
	}
}

// A row that was logged is never changed by the rules: it may be encoded
// again (a batch cut in halves) and the application's own values are not ours.
func TestTheBufferedRowIsNotChangedByTheRules(t *testing.T) {
	original := &row{
		Message: "m", URI: "GET /a?token=1", IP: "203.0.113.24", UserAgent: "curl", UserID: "42",
		Context:  map[string]any{"email": "ada@example.com", "nested": map[string]any{"email": "b@x.io", "list": []any{"p", "q"}}},
		Measures: []measure{{Label: "request", DurationMS: 1.5, Meta: map[string]any{"email": "c@x.io"}}},
	}
	rules := `[{"target":"json","path":"**.email","action":"mask"},{"target":"json","path":"**.list.*","action":"drop"},{"target":"uri","path":"token","action":"drop"},` +
		`{"target":"ip","action":"partial"},{"target":"user_agent","action":"drop"},{"target":"user_id","action":"mask"}]`
	before, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}

	sent, err := rulesOf(t, rules).sendable(original)
	if err != nil {
		t.Fatal(err)
	}

	if after, _ := json.Marshal(original); string(after) != string(before) {
		t.Errorf("the row changed:\n%s\n%s", before, after)
	}
	encoded, err := json.Marshal(sent)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"message":"m","level":0,"level_name":"","logged_at":"","count":0,"uri":"GET /a","ip":"203.0.113.0","user_id":"********",` +
		`"context":{"email":"********","nested":{"email":"********","list":[]}},"runtime":"","measures":[{"label":"request","duration_ms":1.5,"meta":{"email":"********"}}]}`
	// The encoding of the other fields is the row's own: compare the rest as data.
	var gotRow, wantRow map[string]any
	if err := json.Unmarshal(encoded, &gotRow); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &wantRow); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotRow, wantRow) {
		t.Errorf("sent:\n got %s\nwant %s", encoded, want)
	}
}

// The measures are rewritten as data: they must read as their own encoding.
func TestTheMeasuresReadAsTheyAreEncoded(t *testing.T) {
	measures := []measure{
		{Label: "request", DurationMS: 12.25, Meta: map[string]any{"status": json.Number("200"), "path": "/x", "nested": []any{"a", 1.0}}},
		{Label: "job"},
	}
	list, ok := measuresJSON(measures)
	if !ok {
		t.Fatal("measuresJSON gave up")
	}
	direct, err := json.Marshal(measures)
	if err != nil {
		t.Fatal(err)
	}
	viaData, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	// The keys of an object are written in another order, which no reader sees.
	var wantData, gotData any
	if err := json.Unmarshal(direct, &wantData); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(viaData, &gotData); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotData, wantData) {
		t.Errorf("\n%s\n%s", direct, viaData)
	}
}

func TestOnlyTheColumnsARuleCanReachAreRewritten(t *testing.T) {
	for _, c := range []struct {
		rules string
		reach reach
	}{
		{`[{"target":"context","path":"a","action":"mask"}]`, reachContext},
		{`[{"target":"json","path":"email","action":"mask"}]`, reachContext | reachExtra | reachRequestInput | reachJobProps | reachBreadcrumbs},
		{`[{"target":"json","path":"**.email","action":"mask"}]`, reachContext | reachExtra | reachRequestInput | reachJobProps | reachBreadcrumbs | reachMeasures},
		{`[{"target":"json","path":"meta.email","action":"mask"}]`, reachContext | reachExtra | reachRequestInput | reachJobProps | reachBreadcrumbs | reachMeasures},
		{`[{"target":"measures","path":"email","action":"mask"}]`, 0},
		{`[{"target":"measures","path":"Label","action":"mask"}]`, reachMeasures},
		{`[{"target":"user_id","action":"mask"}]`, reachUserID | reachExtra},
		{`[{"target":"uri","path":"a","action":"mask"},{"target":"ip","action":"drop"},{"target":"user_agent","action":"drop"}]`, reachURI | reachIP | reachUserAgent},
	} {
		if got := rulesOf(t, c.rules).reach; got != c.reach {
			t.Errorf("%s reaches %b, want %b", c.rules, got, c.reach)
		}
	}
	// A row no rule can reach is the row itself, not a copy.
	original := &row{Message: "m", Context: map[string]any{"email": "a@b.co"}}
	if sent, err := rulesOf(t, `[{"target":"extra","path":"a","action":"mask"}]`).sendable(original); err != nil || sent != any(original) {
		t.Errorf("sent = %v, %v", sent, err)
	}
	if sent, err := (*ruleSet)(nil).sendable(original); err != nil || sent != any(original) {
		t.Errorf("without rules: sent = %v, %v", sent, err)
	}
}

func TestARowThatCannotBeWalkedIsNotSentUnhidden(t *testing.T) {
	cyclic := map[string]any{}
	cyclic["self"] = cyclic
	set := rulesOf(t, `[{"target":"context","path":"a","action":"mask"}]`)

	if sent, err := set.sendable(&row{Context: cyclic}); err == nil || sent != nil {
		t.Errorf("sent = %v, %v", sent, err)
	}
	if sent, err := set.sendable(&row{Context: map[string]any{"channel": make(chan int)}}); err == nil || sent != nil {
		t.Errorf("sent = %v, %v", sent, err)
	}
	// What encoding/json can write but is not a plain map is read as it would be written.
	type profile struct {
		Email string `json:"email"`
		Tags  []string
	}
	sent, err := set.sendable(&row{Context: map[string]any{"a": "x", "profile": profile{"a@b.co", []string{"t"}}, "n": int64(3), "big": json.Number("12345678901234567890")}})
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(sent)
	var got map[string]any
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	context := got["context"].(map[string]any)
	if context["a"] != "********" || context["profile"].(map[string]any)["email"] != "a@b.co" || context["n"] != 3.0 || !strings.Contains(string(encoded), "12345678901234567890") {
		t.Errorf("context = %v in %s", context, encoded)
	}
}
