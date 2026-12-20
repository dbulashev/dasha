package logs

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

const presetPlan = "plan"

// Every record the preset is meant for holds at least one of Words. A record
// with Substring only inside a longer word (deadlock_timeout) holds none.
type searchPreset struct {
	Substring string
	Words     []string
}

// Mirrors LOG_PRESETS of the frontend. A preset without words narrows nothing beyond its severities.
var searchPresets = map[string]searchPreset{
	"slow":       {Substring: "duration:", Words: []string{"duration"}},
	presetPlan:   {Substring: "plan:", Words: []string{"plan"}},
	"autovacuum": {Substring: "automatic", Words: []string{"automatic"}},
	"deadlock":   {Substring: "deadlock", Words: []string{"deadlock"}},
	// Every LOG message holding "point" holds one of these: "restart point" splits
	// restartpoint, the checkpointer names itself on exit, MultiXact truncation says "checkpointed".
	"checkpoint": {Substring: "point", Words: []string{
		"checkpoint", "checkpoints", "restartpoint", "point", "checkpointer", "checkpointed",
	}},
	"tempFiles":   {Substring: "temporary file", Words: []string{"temporary"}},
	"canceled":    {Substring: "canceling statement", Words: []string{"canceling"}},
	"connections": {},
	"errors":      {},
}

type presetMatch struct {
	// Go to the store while some include holds the preset text.
	Words []string
	// Preset holds the includes with the preset text.
	Preset, Rest []string
}

// The text counts only where neither end is glued to a word character: an
// include edited to deadlock_timeout is another search than deadlock.
func matchPreset(id string, include []string) (presetMatch, error) {
	var m presetMatch

	p, ok := searchPresets[id]
	if id != "" && !ok {
		return m, fmt.Errorf("%w: unknown preset %q", ErrInvalid, id)
	}

	for _, inc := range include {
		if p.Substring != "" && holdsAtBoundary(inc, p.Substring) {
			m.Preset = append(m.Preset, inc)
		} else {
			m.Rest = append(m.Rest, inc)
		}
	}

	if len(m.Preset) > 0 {
		m.Words = p.Words
	}

	return m, nil
}

func holdsAtBoundary(s, sub string) bool {
	s, sub = strings.ToLower(s), strings.ToLower(sub)

	for from := 0; ; {
		i := strings.Index(s[from:], sub)
		if i < 0 {
			return false
		}

		i += from
		end := i + len(sub)
		before, _ := utf8.DecodeLastRuneInString(s[:i])
		after, _ := utf8.DecodeRuneInString(s[end:])

		if (i == 0 || !wordRune(before)) && (end == len(s) || !wordRune(after)) {
			return true
		}

		from = i + 1
	}
}

// Some tokenizers do not split on a dot or an apostrophe between letters.
func wordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("_.'", r)
}
