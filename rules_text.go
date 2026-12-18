package owlogs

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"unicode"
	"unicode/utf8"
)

// How a value is hidden: the text helpers of the partial and mask actions and
// the rewriting of URL query parameters. Port of rules/text.rs.

const (
	hashPrefix = "h:"
	// hashHexLen is the hex characters of a hashed value (the server's).
	hashHexLen = 32
	// partialKept is the characters kept at each end of a text by partial.
	partialKept = 2
	// emailMaxLen is the longest email address (RFC 5321).
	emailMaxLen = 254
)

// isHiddenText tells a text already masked or hashed (by the server, or by
// another rule).
func isHiddenText(text string) bool {
	return text == mask || isHashedText(text)
}

func isHashedText(text string) bool {
	if len(text) != len(hashPrefix)+hashHexLen || !strings.HasPrefix(text, hashPrefix) {
		return false
	}
	for i := len(hashPrefix); i < len(text); i++ {
		c := text[i]
		if !isDigit(c) && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}

	return true
}

// textOf is a value as text: a string as it is, anything else as JSON.
func textOf(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	if number, ok := value.(json.Number); ok {
		return number.String()
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}

	return string(encoded)
}

// isEmail tells one @, something on each side, a dot in the domain, no space:
// an email address, not a sentence that holds an @.
func isEmail(text string) bool {
	at := strings.IndexByte(text, '@')
	if at < 0 || len(text) > emailMaxLen {
		return false
	}
	local, domain := text[:at], text[at+1:]
	if local == "" || strings.Contains(domain, "@") || strings.ContainsFunc(text, unicode.IsSpace) {
		return false
	}
	host, tld, found := strings.Cut(domain, ".")

	return found && host != "" && tld != ""
}

// partial is ***@example.com for an email, the network of an IP, the ends of
// any other text; a value that is not text is hidden whole.
func partial(value any) string {
	text, ok := value.(string)
	if !ok {
		return mask
	}
	if isEmail(text) {
		return "***@" + text[strings.LastIndexByte(text, '@')+1:]
	}
	if _, ok := parseIP(text); ok {
		return truncateIP(text)
	}

	return ends(text)
}

// ends is the first and last characters of a text (ad***ce); a short text is
// hidden whole.
func ends(text string) string {
	runes := []rune(text)
	if len(runes) <= partialKept*3 {
		return mask
	}

	return string(runes[:partialKept]) + "***" + string(runes[len(runes)-partialKept:])
}

// parseIP reads an address as the server does: no zone, no leading zero.
func parseIP(text string) (netip.Addr, bool) {
	addr, err := netip.ParseAddr(text)
	if err != nil || addr.Zone() != "" {
		return netip.Addr{}, false
	}

	return addr, true
}

// truncateIP is an IPv4 address without its last byte (203.0.113.0), an IPv6
// one kept to its /48 (2001:db8:85a3::), and everything else hidden whole.
func truncateIP(ip string) string {
	addr, ok := parseIP(strings.TrimSpace(ip))
	if !ok {
		return mask
	}
	if addr.Is4() {
		octets := addr.As4()

		return fmt.Sprintf("%d.%d.%d.0", octets[0], octets[1], octets[2])
	}
	bytes := addr.As16()

	return fmt.Sprintf("%x:%x:%x::",
		uint16(bytes[0])<<8|uint16(bytes[1]), uint16(bytes[2])<<8|uint16(bytes[3]), uint16(bytes[4])<<8|uint16(bytes[5]))
}

// paramOp is what a rule makes of a name=value parameter.
type paramOp uint8

const (
	paramKeep paramOp = iota
	paramDrop
	// paramSet replaces the value (already encoded).
	paramSet
)

// rewriteQuery rewrites the parameters of uri (its query, and a fragment
// written as one, as OAuth does) that change names. False when none changed.
func rewriteQuery(uri string, change func(name, value string) (paramOp, string)) (string, bool) {
	head, fragment, hasFragment := strings.Cut(uri, "#")
	path, query, hasQuery := strings.Cut(head, "?")
	var newQuery, newFragment string
	var queryChanged, fragmentChanged bool
	if hasQuery {
		newQuery, queryChanged = rewritePairs(query, change)
	}
	if hasFragment && strings.Contains(fragment, "=") {
		newFragment, fragmentChanged = rewritePairs(fragment, change)
	}
	if !queryChanged && !fragmentChanged {
		return "", false
	}
	if !queryChanged {
		newQuery = query
	}
	if !fragmentChanged {
		newFragment = fragment
	}
	var out strings.Builder
	out.Grow(len(uri))
	out.WriteString(path)
	if newQuery != "" {
		out.WriteByte('?')
		out.WriteString(newQuery)
	}
	if newFragment != "" {
		out.WriteByte('#')
		out.WriteString(newFragment)
	}

	return out.String(), true
}

// rewritePairs is a=1&b=2 with the parameters change names rewritten; false
// when none is.
func rewritePairs(pairs string, change func(name, value string) (paramOp, string)) (string, bool) {
	parts := strings.Split(pairs, "&")
	kept := make([]string, 0, len(parts))
	changed := false
	for _, part := range parts {
		name, value, _ := strings.Cut(part, "=")
		switch op, replacement := change(percentDecode(name), value); op {
		case paramKeep:
			kept = append(kept, part)
		case paramDrop:
			changed = true
		default:
			changed = true
			kept = append(kept, name+"="+replacement)
		}
	}
	if !changed {
		return "", false
	}

	return strings.Join(kept, "&"), true
}

// percentDecode is a parameter as the application reads it (pass%77ord is
// password, + a space). What is not valid UTF-8 once decoded is left as it is.
func percentDecode(text string) string {
	if !strings.ContainsAny(text, "%+") {
		return text
	}
	out := make([]byte, 0, len(text))
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case c == '%' && i+2 < len(text) && isHex(text[i+1]) && isHex(text[i+2]):
			out = append(out, unhex(text[i+1])<<4|unhex(text[i+2]))
			i += 2
		case c == '+':
			out = append(out, ' ')
		default:
			out = append(out, c)
		}
	}
	if !utf8.Valid(out) {
		return text
	}

	return string(out)
}

func isHex(c byte) bool { return isDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') }

func unhex(c byte) byte {
	switch {
	case isDigit(c):
		return c - '0'
	case c >= 'a':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}

const upperHex = "0123456789ABCDEF"

// percentEncode is a value written back into a query: what is not plain is
// percent-encoded. *, : and @ stay readable (********, h:..., ***@example.com).
func percentEncode(text string) string {
	var out strings.Builder
	out.Grow(len(text))
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case isAlnum(c) || strings.IndexByte("-._~*:@", c) >= 0:
			out.WriteByte(c)
		default:
			out.WriteByte('%')
			out.WriteByte(upperHex[c>>4])
			out.WriteByte(upperHex[c&0xf])
		}
	}

	return out.String()
}
