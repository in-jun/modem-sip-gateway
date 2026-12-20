// Package number converts phone numbers between the form a network gives
// them in and the international form of ITU-T E.164.
package number

import (
	"errors"
	"strings"
)

// twoDigit lists the two-digit country codes. Zones 1 and 7 have one-digit
// codes and every other code has three digits (ITU-T E.164, list of
// assigned country codes).
var twoDigit = map[string]bool{
	"20": true, "27": true, "30": true, "31": true, "32": true, "33": true, "34": true, "36": true, "39": true,
	"40": true, "41": true, "43": true, "44": true, "45": true, "46": true, "47": true, "48": true, "49": true,
	"51": true, "52": true, "53": true, "54": true, "55": true, "56": true, "57": true, "58": true,
	"60": true, "61": true, "62": true, "63": true, "64": true, "65": true, "66": true,
	"81": true, "82": true, "84": true, "86": true,
	"90": true, "91": true, "92": true, "93": true, "94": true, "95": true, "98": true,
}

// Plan is what a country's numbering plan adds to national numbers.
type Plan struct {
	CountryCode string
	// TrunkPrefix is what a national number is dialed with within the
	// country. ITU-T E.164 recommends "0".
	TrunkPrefix string
}

// DefaultTrunkPrefix is the trunk prefix ITU-T E.164 recommends.
const DefaultTrunkPrefix = "0"

// Valid reports whether s is a number in international form: "+" and up to
// fifteen digits, the first not zero.
func Valid(s string) bool {
	digits, ok := strings.CutPrefix(s, "+")
	if !ok || len(digits) < 4 || len(digits) > 15 || digits[0] == '0' {
		return false
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

var (
	// ErrNotNumber means a string is not a telephone number.
	ErrNotNumber = errors.New("not a telephone number")
	// ErrIncomplete means a string has the form of a telephone number but
	// no digits.
	ErrIncomplete = errors.New("the telephone number is incomplete")
)

// Dialable returns the string to dial for a telephone number as RFC 3966
// writes one, with its visual separators "-", ".", "(" and ")" taken out. A
// global number is "+" and digits. A local number is digits, "*", "#" and
// the letters A to C: what the D command of 3GPP TS 27.007 dials. A string
// that ends with "#" is no number: 3GPP TS 22.030 section 6.5 ends with it
// the codes that make no call but change what the network does for the
// line. A number may hold "*" and "#" before it, as in "*31#01012345678",
// which calls the number without showing the line's own.
func Dialable(s string) (string, error) {
	digits, global := strings.CutPrefix(s, "+")
	b := make([]byte, 0, len(s))
	if global {
		b = append(b, '+')
	}
	for _, c := range []byte(digits) {
		switch {
		case c >= '0' && c <= '9':
			b = append(b, c)
		case c == '-', c == '.', c == '(', c == ')':
		case global:
			return "", ErrNotNumber
		case c == '*', c == '#', c >= 'A' && c <= 'C':
			b = append(b, c)
		case c >= 'a' && c <= 'c':
			b = append(b, c-'a'+'A')
		default:
			return "", ErrNotNumber
		}
	}
	switch n := len(strings.TrimPrefix(string(b), "+")); {
	case n == 0:
		return "", ErrIncomplete
	case global && n > 15, n > 32, b[len(b)-1] == '#':
		return "", ErrNotNumber
	}
	return string(b), nil
}

// PlanOf returns the plan of the country an international number belongs
// to, with the given trunk prefix.
func PlanOf(international, trunkPrefix string) (Plan, error) {
	if !Valid(international) {
		return Plan{}, errors.New("number: " + international + " is not in international form, as +821012345678 is")
	}
	d := international[1:]
	n := 3
	switch {
	case d[0] == '1' || d[0] == '7':
		n = 1
	case twoDigit[d[:2]]:
		n = 2
	}
	return Plan{CountryCode: d[:n], TrunkPrefix: trunkPrefix}, nil
}

// International returns a number the network gave in international form.
// A number that is already international, or is not a national number with
// the trunk prefix, such as a short code or a name, is returned as it is.
func (p Plan) International(n string) string {
	if strings.HasPrefix(n, "+") || p.TrunkPrefix == "" {
		return n
	}
	rest, ok := strings.CutPrefix(n, p.TrunkPrefix)
	if !ok || rest == "" {
		return n
	}
	for _, c := range rest {
		if c < '0' || c > '9' {
			return n
		}
	}
	return "+" + p.CountryCode + rest
}
