package owlogs

import (
	"sort"
	"strings"
)

const (
	minCardDigits = 13
	maxCardDigits = 19
	minIBANLen    = 15
	maxIBANLen    = 34
	minJWTPart    = 10
)

// scrub replaces the card numbers (Luhn), IBANs (ISO 7064 mod 97) and JWTs of
// a text by the mask.
func scrub(text string) string {
	var spans [][2]int
	spans = findCards(text, spans)
	spans = findIBANs(text, spans)
	spans = findJWTs(text, spans)
	if len(spans) == 0 {
		return text
	}
	sort.Slice(spans, func(i, j int) bool {
		if spans[i][0] != spans[j][0] {
			return spans[i][0] < spans[j][0]
		}

		return spans[i][1] < spans[j][1]
	})
	var out strings.Builder
	at := 0
	for _, span := range spans {
		if span[0] < at {
			continue
		}
		out.WriteString(text[at:span[0]])
		out.WriteString(mask)
		at = span[1]
	}
	out.WriteString(text[at:])

	return out.String()
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }

func isUpper(b byte) bool { return b >= 'A' && b <= 'Z' }

func isAlnum(b byte) bool { return isDigit(b) || isUpper(b) || (b >= 'a' && b <= 'z') }

// findCards finds runs of 13 to 19 digits, single spaces or dashes allowed
// between them, starting with 2 to 6 and Luhn-valid, not glued to letters or
// digits.
func findCards(text string, spans [][2]int) [][2]int {
	n := len(text)
	for index := 0; index < n; {
		if !isDigit(text[index]) || (index > 0 && isAlnum(text[index-1])) {
			index++

			continue
		}
		start, end := index, index
		digits := make([]byte, 0, maxCardDigits+1)
		for cursor := index; cursor < n; {
			b := text[cursor]
			if isDigit(b) {
				digits = append(digits, b)
				cursor++
				end = cursor
			} else if (b == ' ' || b == '-') && cursor+1 < n && isDigit(text[cursor+1]) {
				cursor++
			} else {
				break
			}
		}
		bounded := end >= n || !isAlnum(text[end])
		if bounded && len(digits) >= minCardDigits && len(digits) <= maxCardDigits &&
			digits[0] >= '2' && digits[0] <= '6' && luhn(digits) {
			spans = append(spans, [2]int{start, end})
		}
		index = max(end, start+1)
	}

	return spans
}

func luhn(digits []byte) bool {
	sum := 0
	for position := 0; position < len(digits); position++ {
		digit := int(digits[len(digits)-1-position] - '0')
		if position%2 == 1 {
			digit *= 2
			if digit > 9 {
				digit -= 9
			}
		}
		sum += digit
	}

	return sum%10 == 0
}

// findIBANs finds two capitals, two digits, then capitals and digits (single
// spaces allowed between groups), 15 to 34 characters, valid under mod 97.
func findIBANs(text string, spans [][2]int) [][2]int {
	n := len(text)
	for index := 0; index+4 <= n; {
		starts := isUpper(text[index]) && isUpper(text[index+1]) &&
			isDigit(text[index+2]) && isDigit(text[index+3]) &&
			(index == 0 || !isAlnum(text[index-1]))
		if !starts {
			index++

			continue
		}
		compacted := make([]byte, 0, maxIBANLen)
		end := index
		for cursor := index; cursor < n && len(compacted) < maxIBANLen; {
			b := text[cursor]
			if isUpper(b) || isDigit(b) {
				compacted = append(compacted, b)
				cursor++
				end = cursor
			} else if b == ' ' && cursor+1 < n && (isUpper(text[cursor+1]) || isDigit(text[cursor+1])) {
				cursor++
			} else {
				break
			}
		}
		// The longest valid prefix, so that a word typed after the IBAN is not
		// swallowed.
		found := -1
		for length := len(compacted); length >= minIBANLen; length-- {
			boundary := positionAfter(text, index, length)
			if (boundary >= n || !isAlnum(text[boundary])) && ibanValid(compacted[:length]) {
				found = length

				break
			}
		}
		if found >= 0 {
			stop := positionAfter(text, index, found)
			spans = append(spans, [2]int{index, stop})
			index = stop
		} else {
			index = max(end, index+1)
		}
	}

	return spans
}

// positionAfter is the byte just after the first count letters and digits from
// start (spaces skipped).
func positionAfter(text string, start, count int) int {
	seen, cursor := 0, start
	for cursor < len(text) && seen < count {
		if text[cursor] != ' ' {
			seen++
		}
		cursor++
	}

	return cursor
}

func ibanValid(iban []byte) bool {
	remainder := 0
	for _, b := range append(append([]byte{}, iban[4:]...), iban[:4]...) {
		switch {
		case isDigit(b):
			remainder = (remainder*10 + int(b-'0')) % 97
		case isUpper(b):
			remainder = (remainder*100 + int(b-'A') + 10) % 97
		default:
			return false
		}
	}

	return remainder == 1
}

func base64url(b byte) bool { return isAlnum(b) || b == '-' || b == '_' }

// findJWTs finds "eyJ" headers followed by a payload and a signature in
// base64url, each part at least 10 characters.
func findJWTs(text string, spans [][2]int) [][2]int {
	from := 0
	for from < len(text) {
		offset := strings.Index(text[from:], "eyJ")
		if offset < 0 {
			break
		}
		start := from + offset
		from = start + 3
		if start > 0 && base64url(text[start-1]) {
			continue
		}
		cursor, parts := start, 0
		for {
			partStart := cursor
			for cursor < len(text) && base64url(text[cursor]) {
				cursor++
			}
			if cursor-partStart < minJWTPart {
				break
			}
			parts++
			if parts == 3 || cursor >= len(text) || text[cursor] != '.' {
				break
			}
			cursor++
		}
		if parts == 3 {
			spans = append(spans, [2]int{start, cursor})
			from = cursor
		}
	}

	return spans
}
