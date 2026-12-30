package forksecrets_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/x/forksecrets"
)

const utilsDir = "../../../site/src/pages/AgentsPage/utils"

type ruleset struct {
	Version int `json:"version"`
	Rules   []struct {
		ID      string `json:"id"`
		Pattern string `json:"pattern"`
	} `json:"rules"`
}

type fixtures struct {
	Secrets []struct {
		Name  string   `json:"name"`
		Parts []string `json:"parts"`
		Rules []string `json:"rules"`
	} `json:"secrets"`
	Benign []string `json:"benign"`
}

func readUtil(t *testing.T, name string, v any) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(utilsDir, name))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, v))
	return data
}

func ruleIDs(text string) []string {
	ids := []string{}
	for _, m := range forksecrets.Scan(text) {
		if !slices.Contains(ids, m.RuleID) {
			ids = append(ids, m.RuleID)
		}
	}
	return ids
}

func TestRulesetIsPortableCopy(t *testing.T) {
	t.Parallel()
	var rules ruleset
	browser := readUtil(t, "forkSecretRules.json", &rules)
	server, err := os.ReadFile("rules.json")
	require.NoError(t, err)
	require.Equal(t, string(browser), string(server), "run go generate ./coderd/x/forksecrets")
	require.Equal(t, 1, rules.Version)
	for _, r := range rules.Rules {
		// Inline flags would mean something else, or nothing, in JavaScript.
		require.NotContains(t, strings.ReplaceAll(r.Pattern, "(?:", ""), "(?", "rule %s", r.ID)
	}
}

func TestScanMatchesBrowserFixtures(t *testing.T) {
	t.Parallel()
	var rules ruleset
	readUtil(t, "forkSecretRules.json", &rules)
	var f fixtures
	readUtil(t, "forkSecretFixtures.json", &f)
	require.NotEmpty(t, f.Secrets)
	require.NotEmpty(t, f.Benign)

	covered := map[string]bool{}
	for _, secret := range f.Secrets {
		text := strings.Join(secret.Parts, "")
		require.Equal(t, secret.Rules, ruleIDs(text), secret.Name)
		require.Empty(t, forksecrets.Scan(forksecrets.Redact(text)), secret.Name)
		for _, id := range secret.Rules {
			covered[id] = true
		}
	}
	for _, r := range rules.Rules {
		require.True(t, covered[r.ID], "rule %s has no fixture", r.ID)
	}
	for _, text := range f.Benign {
		require.Empty(t, ruleIDs(text), text)
		require.Equal(t, text, forksecrets.Redact(text))
	}
}

func TestRedactKeepsTheTextAround(t *testing.T) {
	t.Parallel()
	// Built at run time so no complete token shape sits in the repository.
	token := "ghp" + "_" + strings.Repeat("aB3", 12)
	password := "hunter2" + "-Correct9Horse"
	require.Equal(t,
		"Use [redacted] for é, then password=[redacted] and token: [redacted].",
		forksecrets.Redact("Use "+token+" for é, then password="+password+" and token: "+token+"."),
	)
}
