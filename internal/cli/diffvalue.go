package cli

import (
	"encoding/json"
	"strconv"
)

// windowLead is how many characters a window shows before the first
// difference (spec §6.4), and windowFrom is the first position of that
// difference from which a window replaces the end cut.
const (
	windowLead = 20
	windowFrom = 60
)

// diffValues formats the two sides of a diff entry as the divergence report
// does (spec §6.4, §8.4), made safe to print. When both sides are JSON
// strings and the end cut would hide where they differ, each long side is a
// window around the change instead. Escaping happens after the cut, as in
// diffValue.
func diffValues(expected, received []byte) (string, string) {
	if expected != nil && received != nil {
		a, b := []rune(string(expected)), []rune(string(received))
		if pos := firstDiff(a, b); max(len(a), len(b)) > reportValueRunes && pos >= windowFrom &&
			jsonString(expected) && jsonString(received) {
			return printable(windowValue(a, pos)), printable(windowValue(b, pos))
		}
	}
	return diffValue(expected), diffValue(received)
}

// jsonString reports whether v is a JSON string. Compact JSON starts a
// string, and only a string, with a quote.
func jsonString(v []byte) bool {
	return len(v) > 0 && v[0] == '"' && json.Valid(v)
}

// firstDiff is the first position where a and b differ, or the length of
// the shorter one when it is a prefix of the other. Two valid JSON strings
// never are, but diffValues calls it before it checks that.
func firstDiff(a, b []rune) int {
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

// windowValue shows s from windowLead characters before pos, in at most
// reportValueRunes characters, marks included. A value that fits is shown
// whole.
func windowValue(s []rune, pos int) string {
	if len(s) <= reportValueRunes {
		return string(s)
	}
	start := escapeStart(s, pos-windowLead)
	rest := s[start:]
	if len(rest)+1 <= reportValueRunes {
		return "…" + string(rest)
	}
	return "…" + string(rest[:reportValueRunes-2]) + "…"
}

// escapeStart moves start back to the beginning of the JSON escape sequence
// of the string s that contains it, if any: \x, \uXXXX, or a surrogate pair
// \uXXXX\uXXXX as one sequence.
func escapeStart(s []rune, start int) int {
	for i := 1; i < len(s) && i < start; {
		if s[i] != '\\' {
			i++
			continue
		}
		n := escapeLen(s, i)
		if start < i+n {
			return i
		}
		i += n
	}
	return start
}

// escapeLen is the length of the escape sequence that starts at s[i], a
// backslash. The caller has checked that the value is valid JSON, so a
// truncated or malformed sequence cannot happen; the branches for it are
// defensive and count it as what is there.
func escapeLen(s []rune, i int) int {
	if i+1 >= len(s) || s[i+1] != 'u' {
		return min(2, len(s)-i)
	}
	hi, ok := unit(s, i)
	if !ok {
		return min(2, len(s)-i)
	}
	if hi >= 0xD800 && hi < 0xDC00 && i+7 < len(s) && s[i+6] == '\\' && s[i+7] == 'u' {
		if lo, ok := unit(s, i+6); ok && lo >= 0xDC00 && lo < 0xE000 {
			return 12
		}
	}
	return 6
}

// unit parses the \uXXXX escape at s[i].
func unit(s []rune, i int) (uint64, bool) {
	if i+6 > len(s) {
		return 0, false
	}
	v, err := strconv.ParseUint(string(s[i+2:i+6]), 16, 32)
	return v, err == nil
}
