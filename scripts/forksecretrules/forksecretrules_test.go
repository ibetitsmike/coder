// Package forksecretrules_test is fork code for the fork-secret-warnings
// experiment. The browser scans chat text with the portable ruleset in
// site/src/pages/AgentsPage/utils/forkSecretRules.json. This test proves that
// Go RE2 reads every pattern and finds the same rules as the browser in the
// shared synthetic fixtures, so a Go scanner can reuse the ruleset as is.
package forksecretrules_test

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const utilsDir = "../../site/src/pages/AgentsPage/utils"

type rule struct {
	ID              string   `json:"id"`
	Label           string   `json:"label"`
	Pattern         string   `json:"pattern"`
	CaseInsensitive bool     `json:"caseInsensitive"`
	MatchGroup      *int     `json:"matchGroup"`
	ValueGroup      *int     `json:"valueGroup"`
	MinEntropy      *float64 `json:"minEntropy"`
	MinClasses      *int     `json:"minClasses"`
	ExcludeValue    string   `json:"excludeValue"`

	regex   *regexp.Regexp
	exclude *regexp.Regexp
}

type fixtures struct {
	Secrets []struct {
		Name  string   `json:"name"`
		Parts []string `json:"parts"`
		Rules []string `json:"rules"`
	} `json:"secrets"`
	Benign []string `json:"benign"`
}

func readJSON(t *testing.T, name string, v any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(utilsDir, name))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, v))
}

func loadRules(t *testing.T) []rule {
	t.Helper()
	var ruleset struct {
		Version int    `json:"version"`
		Rules   []rule `json:"rules"`
	}
	readJSON(t, "forkSecretRules.json", &ruleset)
	require.Equal(t, 1, ruleset.Version)
	require.NotEmpty(t, ruleset.Rules)
	for i := range ruleset.Rules {
		r := &ruleset.Rules[i]
		// Inline flags would mean something else, or nothing, in JavaScript.
		pattern := strings.ReplaceAll(r.Pattern, "(?:", "")
		require.NotContains(t, pattern, "(?", "rule %s", r.ID)
		if r.CaseInsensitive {
			r.regex = regexp.MustCompile("(?i)" + r.Pattern)
		} else {
			r.regex = regexp.MustCompile(r.Pattern)
		}
		if r.ExcludeValue != "" {
			r.exclude = regexp.MustCompile(r.ExcludeValue)
		}
		if r.MatchGroup != nil {
			require.LessOrEqual(t, *r.MatchGroup, r.regex.NumSubexp(), "rule %s", r.ID)
		}
		if r.ValueGroup != nil {
			require.LessOrEqual(t, *r.ValueGroup, r.regex.NumSubexp(), "rule %s", r.ID)
		}
	}
	return ruleset.Rules
}

func entropy(value string) float64 {
	runes := []rune(value)
	counts := map[rune]int{}
	for _, r := range runes {
		counts[r]++
	}
	var bits float64
	for _, count := range counts {
		p := float64(count) / float64(len(runes))
		bits -= p * math.Log2(p)
	}
	return bits
}

var charClasses = []*regexp.Regexp{
	regexp.MustCompile(`[a-z]`),
	regexp.MustCompile(`[A-Z]`),
	regexp.MustCompile(`[0-9]`),
	regexp.MustCompile(`[^a-zA-Z0-9]`),
}

func classes(value string) int {
	n := 0
	for _, re := range charClasses {
		if re.MatchString(value) {
			n++
		}
	}
	return n
}

// ruleIDs mirrors scanForkSecrets in forkSecretScan.ts: the distinct rule IDs
// of all matches, ordered by match start and then end.
func ruleIDs(rules []rule, text string) []string {
	type match struct {
		id         string
		start, end int
	}
	var matches []match
	for _, r := range rules {
		for _, loc := range r.regex.FindAllStringSubmatchIndex(text, -1) {
			if loc[0] == loc[1] {
				continue
			}
			start, end := loc[0], loc[1]
			if r.MatchGroup != nil {
				g := *r.MatchGroup
				if loc[2*g] < 0 {
					continue
				}
				start, end = loc[2*g], loc[2*g+1]
			}
			value := text[start:end]
			if r.ValueGroup != nil {
				g := *r.ValueGroup
				if loc[2*g] < 0 {
					continue
				}
				value = text[loc[2*g]:loc[2*g+1]]
			}
			if r.MinEntropy != nil && entropy(value) < *r.MinEntropy {
				continue
			}
			if r.MinClasses != nil && classes(value) < *r.MinClasses {
				continue
			}
			if r.exclude != nil && r.exclude.MatchString(value) {
				continue
			}
			matches = append(matches, match{id: r.ID, start: start, end: end})
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].start != matches[j].start {
			return matches[i].start < matches[j].start
		}
		return matches[i].end < matches[j].end
	})
	ids := []string{}
	seen := map[string]bool{}
	for _, m := range matches {
		if !seen[m.id] {
			seen[m.id] = true
			ids = append(ids, m.id)
		}
	}
	return ids
}

func TestRulesetMatchesBrowserFixtures(t *testing.T) {
	t.Parallel()
	rules := loadRules(t)
	var f fixtures
	readJSON(t, "forkSecretFixtures.json", &f)
	require.NotEmpty(t, f.Secrets)
	require.NotEmpty(t, f.Benign)

	covered := map[string]bool{}
	for _, secret := range f.Secrets {
		require.Equal(t, secret.Rules, ruleIDs(rules, strings.Join(secret.Parts, "")), secret.Name)
		for _, id := range secret.Rules {
			covered[id] = true
		}
	}
	for _, r := range rules {
		require.True(t, covered[r.ID], "rule %s has no fixture", r.ID)
	}
	for _, text := range f.Benign {
		require.Empty(t, ruleIDs(rules, text), text)
	}
}
