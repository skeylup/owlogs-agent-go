package owlogs

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"strings"
	"unicode"
)

const mask = "********"

// builtinSubstrings are matched in the key with its separators removed
// ("credit_card" matches "creditCardNumber"). They mirror the shared contract
// of the Owlogs agents; contract_test.go checks them against it.
var builtinSubstrings = []string{
	"password", "passwd", "passphrase", "passcode", "secret", "token", "key",
	"authorization", "cookie", "credential", "signature", "twofactor",
	"onetimecode", "recoverycode", "backupcode", "verificationcode",
	"securitycode", "creditcard", "cardnumber", "accountnumber",
	"routingnumber", "sortcode", "bankaccount", "socialsecurity", "sessionid",
	"sessid", "connectionstring",
}

// builtinSegments are matched as whole segments of the key, or a run of
// consecutive ones ("exp_month"): "pin" never matches "shipping".
var builtinSegments = []string{
	"otp", "totp", "hotp", "mfa", "2fa", "pin", "pwd", "pw", "auth", "jwt",
	"bearer", "csrf", "xsrf", "dsn", "salt", "card", "pan", "cvc", "cvv",
	"cvv2", "cvn", "csc", "last4", "last_four", "exp_month", "exp_year",
	"expiry", "expiry_month", "expiry_year", "expiration_month",
	"expiration_year", "pm_type", "stripe_id", "payment_method",
	"billing_details", "billing_address", "shipping_details", "customer_email",
	"customer_phone", "customer_address", "customer_name", "customer_details",
	"customer_tax_ids", "receipt_email", "iban", "bban", "bic", "swift", "rib",
	"ssn", "nir", "nif", "nino", "passport", "tax_id", "national_id", "id_card",
	"id_number",
}

// redactor hides the values whose key is sensitive and, in the other strings,
// card numbers, IBANs and JWTs. The zero value hides nothing.
type redactor struct {
	// substrings are compact (no separator) and lowercase.
	substrings []string
	// segments are "_seg1_seg2_", lowercase.
	segments []string
	// single holds the segments made of one word, for the plain fast path.
	single map[string]bool
	// values turns on the card, IBAN and JWT detectors.
	values bool
}

// newRedactor precomputes the patterns once: the built-in lists (unless
// builtin is false) and the application's own, matched like the built-in
// substrings.
func newRedactor(builtin bool, extra []string, values bool) redactor {
	r := redactor{values: values}
	if builtin {
		for _, pattern := range builtinSubstrings {
			r.substrings = append(r.substrings, compact(pattern))
		}
		for _, pattern := range builtinSegments {
			r.segments = append(r.segments, wrapped(split(pattern)))
		}
	}
	r.single = map[string]bool{}
	for _, pattern := range r.segments {
		if word := pattern[1 : len(pattern)-1]; !strings.Contains(word, "_") {
			r.single[word] = true
		}
	}
	seen := map[string]bool{}
	for _, pattern := range r.substrings {
		seen[pattern] = true
	}
	for _, pattern := range extra {
		if c := compact(pattern); c != "" && !seen[c] {
			seen[c] = true
			r.substrings = append(r.substrings, c)
		}
	}

	return r
}

// split cuts a key into lowercase segments, on every character that is not a
// letter or a digit and on camelCase ("APIKey" is api, key; "cvv2" and "last4"
// stay whole).
func split(key string) []string {
	runes := []rune(key)
	var parts []string
	var current []rune
	for i, c := range runes {
		if !unicode.IsLetter(c) && !unicode.IsNumber(c) {
			if len(current) > 0 {
				parts = append(parts, string(current))
				current = current[:0]
			}

			continue
		}
		if unicode.IsUpper(c) && len(current) > 0 {
			previous := runes[i-1]
			nextIsLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(previous) || (previous >= '0' && previous <= '9') ||
				(unicode.IsUpper(previous) && nextIsLower) {
				parts = append(parts, string(current))
				current = current[:0]
			}
		}
		current = append(current, unicode.ToLower(c))
	}
	if len(current) > 0 {
		parts = append(parts, string(current))
	}

	return parts
}

func compact(pattern string) string { return strings.Join(split(pattern), "") }

func wrapped(parts []string) string { return "_" + strings.Join(parts, "_") + "_" }

func (p redactor) sensitive(key string) bool {
	if key == "" || (len(p.substrings) == 0 && len(p.segments) == 0) {
		return false
	}
	if isPlain(key) {
		return p.sensitivePlain(key)
	}
	parts := split(key)

	return p.matches(strings.Join(parts, ""), wrapped(parts))
}

// sensitivePlain is the common shape, a snake_case key: its segments are its
// words, nothing to split.
func (p redactor) sensitivePlain(key string) bool {
	if !strings.Contains(key, "_") {
		// One segment: a segment pattern matches it only as that very word.
		for _, pattern := range p.substrings {
			if strings.Contains(key, pattern) {
				return true
			}
		}

		return p.single[key]
	}

	return p.matches(strings.ReplaceAll(key, "_", ""), "_"+key+"_")
}

func (p redactor) matches(compacted, wrappedKey string) bool {
	for _, pattern := range p.substrings {
		if strings.Contains(compacted, pattern) {
			return true
		}
	}
	for _, pattern := range p.segments {
		if strings.Contains(wrappedKey, pattern) {
			return true
		}
	}

	return false
}

// isPlain reports lowercase ASCII words joined by single underscores: split
// would give back its words.
func isPlain(key string) bool {
	if key == "" || key[0] == '_' || key[len(key)-1] == '_' || strings.Contains(key, "__") {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}

	return true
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
	case string:
		if p.values {
			return scrub(v)
		}

		return v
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
