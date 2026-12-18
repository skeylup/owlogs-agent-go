package owlogs

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// The shared redaction contract lives in the Owlogs monorepo; the test skips in
// the published copy of this package.
const redactionContract = "../../crates/owlogs-protocol/contract/redaction.json"

func TestTheBuiltinListsFollowTheContract(t *testing.T) {
	data, err := os.ReadFile(redactionContract)
	if err != nil {
		t.Skip("the contract lives in the owlogs-rust monorepo")
	}
	var c struct {
		Mask       string   `json:"mask"`
		Substrings []string `json:"substrings"`
		Segments   []string `json:"segments"`
		Values     []string `json:"values"`
		Cases      struct {
			Masked []string `json:"masked"`
			Kept   []string `json:"kept"`
		} `json:"cases"`
		ValueCases []struct {
			In  string `json:"in"`
			Out string `json:"out"`
		} `json:"value_cases"`
	}
	if err := json.Unmarshal(data, &c); err != nil {
		t.Fatal(err)
	}

	if c.Mask != mask {
		t.Errorf("mask = %q, contract %q", mask, c.Mask)
	}
	if !reflect.DeepEqual(builtinSubstrings, c.Substrings) {
		t.Errorf("substrings differ from the contract:\n%v\n%v", builtinSubstrings, c.Substrings)
	}
	if !reflect.DeepEqual(builtinSegments, c.Segments) {
		t.Errorf("segments differ from the contract:\n%v\n%v", builtinSegments, c.Segments)
	}
	if !reflect.DeepEqual(c.Values, []string{"card", "iban", "jwt"}) {
		t.Errorf("values = %v: add the detector here", c.Values)
	}

	r := newRedactor(true, nil, true)
	for _, key := range c.Cases.Masked {
		if !r.sensitive(key) {
			t.Errorf("%q should be masked", key)
		}
	}
	for _, key := range c.Cases.Kept {
		if r.sensitive(key) {
			t.Errorf("%q should be kept", key)
		}
	}
	for _, tc := range c.ValueCases {
		if got := r.value("note", tc.In); got != tc.Out {
			t.Errorf("value(%q) = %q, want %q", tc.In, got, tc.Out)
		}
	}
}

func TestKeysAreSplitOnSeparatorsAndCamelCase(t *testing.T) {
	for key, want := range map[string][]string{
		"X-Api-Key":      {"x", "api", "key"},
		"APIKey":         {"api", "key"},
		"pmLastFour":     {"pm", "last", "four"},
		"cvv2":           {"cvv2"},
		"last4":          {"last4"},
		"2fa_code":       {"2fa", "code"},
		"__card..number": {"card", "number"},
	} {
		if got := split(key); !reflect.DeepEqual(got, want) {
			t.Errorf("split(%q) = %v, want %v", key, got, want)
		}
	}
}

func TestExtraPatternsAddToTheBuiltinOnesOrReplaceThem(t *testing.T) {
	extra := []string{"internal_note", " "}
	with := newRedactor(true, extra, false)
	if !with.sensitive("internalNote") || !with.sensitive("password") {
		t.Error("extra patterns must add to the built-in ones")
	}
	only := newRedactor(false, extra, false)
	if !only.sensitive("internal_note") || only.sensitive("password") {
		t.Error("builtin off keeps only the extra patterns")
	}
	if (redactor{}).sensitive("password") || newRedactor(false, nil, false).sensitive("x") {
		t.Error("an empty redactor hides nothing")
	}
}

func TestThePlainPathAgreesWithTheSplitPath(t *testing.T) {
	r := newRedactor(true, nil, false)
	for _, key := range []string{
		"pin", "shipping", "card_exp_month", "exp", "user_pin_code",
		"pm_last_four", "description", "last4",
	} {
		if !isPlain(key) {
			t.Fatalf("%q should be plain", key)
		}
		parts := split(key)
		if got, want := r.sensitive(key), r.matches(compact(key), wrapped(parts)); got != want {
			t.Errorf("%q: plain %v, split %v", key, got, want)
		}
	}
	for _, key := range []string{"_pin", "a__b", "Pin", "a-b"} {
		if isPlain(key) {
			t.Errorf("%q should not be plain", key)
		}
	}
}
