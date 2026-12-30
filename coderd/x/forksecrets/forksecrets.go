// Package forksecrets is fork code: it finds values in text that look like
// credentials, with the ruleset that the browser uses for the
// fork-secret-warnings experiment.
package forksecrets

import (
	_ "embed"
	"encoding/json"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

//go:generate cp ../../../site/src/pages/AgentsPage/utils/forkSecretRules.json rules.json

// rulesJSON is a copy of the browser's ruleset, whose $comment documents the
// format.
//
//go:embed rules.json
var rulesJSON []byte

// Redacted replaces a credential in the text that Redact returns.
const Redacted = "[redacted]"

type rule struct {
	ID              string  `json:"id"`
	Pattern         string  `json:"pattern"`
	CaseInsensitive bool    `json:"caseInsensitive"`
	MatchGroup      int     `json:"matchGroup"`
	ValueGroup      int     `json:"valueGroup"`
	MinEntropy      float64 `json:"minEntropy"`
	MinClasses      int     `json:"minClasses"`
	ExcludeValue    string  `json:"excludeValue"`

	regex   *regexp.Regexp
	exclude *regexp.Regexp
}

var rules = sync.OnceValue(func() []rule {
	var ruleset struct {
		Rules []rule `json:"rules"`
	}
	if err := json.Unmarshal(rulesJSON, &ruleset); err != nil {
		panic("forksecrets: invalid embedded ruleset: " + err.Error())
	}
	for i := range ruleset.Rules {
		r := &ruleset.Rules[i]
		pattern := r.Pattern
		if r.CaseInsensitive {
			pattern = "(?i)" + pattern
		}
		r.regex = regexp.MustCompile(pattern)
		if r.ExcludeValue != "" {
			r.exclude = regexp.MustCompile(r.ExcludeValue)
		}
	}
	return ruleset.Rules
})

// Match is a place in a text that looks like a credential. It never holds the
// value, so a caller cannot log it by accident.
type Match struct {
	RuleID string
	// Start and End are the byte offsets of the match.
	Start, End int
	// ValueStart and ValueEnd are the byte offsets of the credential itself,
	// such as the part after "password=".
	ValueStart, ValueEnd int
}

// Scan returns the places in text that look like credentials, ordered by
// start and then end. Matches of different rules can overlap.
func Scan(text string) []Match {
	var matches []Match
	for _, r := range rules() {
		for _, loc := range r.regex.FindAllStringSubmatchIndex(text, -1) {
			// Group 0 is the whole match, so a rule without groups uses it.
			start, end := loc[2*r.MatchGroup], loc[2*r.MatchGroup+1]
			valueStart, valueEnd := start, end
			if r.ValueGroup > 0 {
				valueStart, valueEnd = loc[2*r.ValueGroup], loc[2*r.ValueGroup+1]
			}
			if start < 0 || valueStart < 0 || start == end || !r.isSecret(text[valueStart:valueEnd]) {
				continue
			}
			matches = append(matches, Match{RuleID: r.ID, Start: start, End: end, ValueStart: valueStart, ValueEnd: valueEnd})
		}
	}
	slices.SortStableFunc(matches, func(a, b Match) int {
		if a.Start != b.Start {
			return a.Start - b.Start
		}
		return a.End - b.End
	})
	return matches
}

// Redact returns text with every credential that Scan finds replaced by
// Redacted.
func Redact(text string) string {
	matches := Scan(text)
	if len(matches) == 0 {
		return text
	}
	slices.SortFunc(matches, func(a, b Match) int { return a.ValueStart - b.ValueStart })
	var b strings.Builder
	end := 0
	for _, m := range matches {
		if m.ValueStart >= end {
			_, _ = b.WriteString(text[end:m.ValueStart])
			_, _ = b.WriteString(Redacted)
		}
		end = max(end, m.ValueEnd)
	}
	_, _ = b.WriteString(text[end:])
	return b.String()
}

func (r rule) isSecret(value string) bool {
	return entropy(value) >= r.MinEntropy &&
		charClasses(value) >= r.MinClasses &&
		(r.exclude == nil || !r.exclude.MatchString(value))
}

// entropy is the Shannon entropy of value in bits per character.
func entropy(value string) float64 {
	counts := map[rune]int{}
	for _, c := range value {
		counts[c]++
	}
	total := float64(utf8.RuneCountInString(value))
	var bits float64
	for _, count := range counts {
		p := float64(count) / total
		bits -= p * math.Log2(p)
	}
	return bits
}

// charClasses is how many of lower case, upper case, digit and other value
// contains.
func charClasses(value string) int {
	var lower, upper, digit, other int
	for _, c := range value {
		switch {
		case c >= 'a' && c <= 'z':
			lower = 1
		case c >= 'A' && c <= 'Z':
			upper = 1
		case c >= '0' && c <= '9':
			digit = 1
		default:
			other = 1
		}
	}
	return lower + upper + digit + other
}
