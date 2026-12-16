package forkmcpschema_test

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/x/chatd/forkmcpschema"
)

var updateGoldenFiles = flag.Bool("update", false, "update golden files")

// TestResolveGolden resolves every testdata/*.json schema and compares the
// result with testdata/<name>.resolved.golden. Run with -update to
// regenerate the golden files.
func TestResolveGolden(t *testing.T) {
	t.Parallel()

	for name, raw := range testSchemas(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var original, unchanged map[string]any
			require.NoError(t, json.Unmarshal(raw, &original))
			require.NoError(t, json.Unmarshal(raw, &unchanged))
			resolved, err := forkmcpschema.Resolve(original)
			require.Equal(t, unchanged, original, "Resolve must not change its input")

			result := map[string]any{}
			if err != nil {
				// The test schemas put "secret-token" in reference values, as
				// a credential would be. An error must never repeat them.
				require.NotContains(t, err.Error(), "secret-token")
				result["error"] = err.Error()
			} else {
				encoded, err := json.Marshal(resolved)
				require.NoError(t, err)
				require.NotRegexp(t, `"(\$ref|\$defs|definitions|\$schema|\$id)":`, string(encoded))
				result["resolved"] = resolved
			}
			requireGolden(t, filepath.Join("testdata", name+".resolved.golden"), result)
		})
	}
}

func TestResolveBounds(t *testing.T) {
	t.Parallel()

	// Each definition references the next one twice, so 20 definitions
	// expand to about a million nodes.
	defs := map[string]any{}
	for i := range 20 {
		next := map[string]any{"$ref": fmt.Sprintf("#/$defs/d%d", i+1)}
		defs[fmt.Sprintf("d%d", i)] = map[string]any{
			"type":       "object",
			"properties": map[string]any{"l": next, "r": next},
		}
	}
	defs["d20"] = map[string]any{"type": "string"}
	_, err := forkmcpschema.Resolve(map[string]any{
		"type":       "object",
		"properties": map[string]any{"tree": map[string]any{"$ref": "#/$defs/d0"}},
		"$defs":      defs,
	})
	require.ErrorContains(t, err, "the schema expands past 10000 nodes")

	deep := map[string]any{"type": "string"}
	for range 70 {
		deep = map[string]any{"type": "object", "properties": map[string]any{"x": deep}}
	}
	_, err = forkmcpschema.Resolve(deep)
	require.ErrorContains(t, err, "the schema nests deeper than 64 levels")
}

func TestResolveSharesNothing(t *testing.T) {
	t.Parallel()

	original := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"a": map[string]any{"$ref": "#/$defs/tags"},
			"b": map[string]any{"$ref": "#/$defs/tags"},
		},
		"$defs": map[string]any{
			"tags": map[string]any{"type": "array", "enum": []any{[]any{"x"}}},
		},
	}
	resolved, err := forkmcpschema.Resolve(original)
	require.NoError(t, err)
	properties := resolved["properties"].(map[string]any)
	properties["a"].(map[string]any)["type"] = "string"
	properties["a"].(map[string]any)["enum"].([]any)[0].([]any)[0] = "y"
	require.Equal(t, "array", properties["b"].(map[string]any)["type"])
	require.Equal(t, "x", properties["b"].(map[string]any)["enum"].([]any)[0].([]any)[0])
	defs := original["$defs"].(map[string]any)["tags"].(map[string]any)
	require.Equal(t, "array", defs["type"])
	require.Equal(t, "x", defs["enum"].([]any)[0].([]any)[0])
}

// testSchemas reads every testdata/*.json schema, keyed by file name
// without the extension.
func testSchemas(t *testing.T) map[string][]byte {
	t.Helper()
	inputs, err := filepath.Glob(filepath.Join("testdata", "*.json"))
	require.NoError(t, err)
	require.NotEmpty(t, inputs)
	schemas := make(map[string][]byte, len(inputs))
	for _, input := range inputs {
		raw, err := os.ReadFile(input)
		require.NoError(t, err)
		schemas[strings.TrimSuffix(filepath.Base(input), ".json")] = raw
	}
	return schemas
}

func requireGolden(t *testing.T, path string, value any) {
	t.Helper()
	got, err := json.MarshalIndent(value, "", "  ")
	require.NoError(t, err)
	got = append(got, '\n')
	if *updateGoldenFiles {
		require.NoError(t, os.WriteFile(path, got, 0o600))
		return
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err, "run with -update to create the golden file")
	require.Equal(t, string(want), string(got))
}
