// Package pattern folds log messages into templates: the variable parts of a
// line are masked so structurally identical messages compare equal.
package pattern

import (
	"regexp"
	"strings"
)

// Order matters: quoted literals, LSNs and hex go before bare numbers, or an LSN
// like 2E/28E36B88 leaves letter residue and splits the group.
var (
	reQuoted = regexp.MustCompile(`'[^']*'|"[^"]*"`)
	reLSN    = regexp.MustCompile(`\b[0-9a-fA-F]+/[0-9a-fA-F]+\b`)
	reHex    = regexp.MustCompile(`\b0x[0-9a-fA-F]+\b`)
	reNumber = regexp.MustCompile(`\d+(?:\.\d+)?`)
)

const Placeholder = "<*>"

func mask(s, placeholder string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = reQuoted.ReplaceAllString(s, placeholder)

	return maskBare(s, placeholder)
}

func maskBare(s, placeholder string) string {
	s = reLSN.ReplaceAllString(s, placeholder)
	s = reHex.ReplaceAllString(s, placeholder)
	s = reNumber.ReplaceAllString(s, placeholder)

	return s
}

func Key(s string) string {
	return mask(s, "?")
}

// SQLKey is Key for a statement: double quotes hold an identifier there, and
// masking it would merge statements over different tables.
func SQLKey(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = reQuoted.ReplaceAllStringFunc(s, func(q string) string {
		if q[0] == '"' {
			return q
		}

		return "?"
	})

	return maskBare(s, "?")
}

func Display(s string) string {
	return mask(s, Placeholder)
}
