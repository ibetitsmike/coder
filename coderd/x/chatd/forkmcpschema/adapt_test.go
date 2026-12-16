package forkmcpschema_test

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"charm.land/fantasy/schema"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/x/chatd/forkmcpschema"
)

// goldenProviders are the providers that each adapted golden file records.
var goldenProviders = []string{"anthropic", "bedrock", "google", "openai-compat"}

// TestAdaptGolden converts every testdata/*.json schema for each provider
// and compares the results with testdata/<name>.adapted.golden. Run with
// -update to regenerate the golden files.
func TestAdaptGolden(t *testing.T) {
	t.Parallel()

	for name, raw := range testSchemas(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			results := map[string]any{}
			for _, provider := range goldenProviders {
				var original, unchanged map[string]any
				require.NoError(t, json.Unmarshal(raw, &original))
				require.NoError(t, json.Unmarshal(raw, &unchanged))
				family := forkmcpschema.FamilyFor(provider)
				properties, required, err := forkmcpschema.Adapt(original, family)
				require.Equal(t, unchanged, original, "Adapt must not change its input")
				if err != nil {
					require.NotContains(t, err.Error(), "secret-token")
					results[provider] = map[string]any{"error": err.Error()}
					continue
				}
				requireDialect(t, family, properties)
				result := map[string]any{"properties": properties}
				if len(required) > 0 {
					result["required"] = required
				}
				encoded, err := json.Marshal(result)
				require.NoError(t, err)
				var golden map[string]any
				require.NoError(t, json.Unmarshal(encoded, &golden))
				results[provider] = golden
				// BuildToolDefinitions normalizes the copy in place, which
				// must not reach the original schema.
				schema.Normalize(map[string]any{"type": "object", "properties": properties})
				require.Equal(t, unchanged, original)
			}
			requireGolden(t, filepath.Join("testdata", name+".adapted.golden"), results)
		})
	}
}

// TestAdaptNeverTightens validates arguments that the original schema
// accepts against the copy each provider family receives.
func TestAdaptNeverTightens(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		schema   string
		instance string
	}{{
		name:     "AnyOfRequiredStaysInItsBranch",
		schema:   `{"properties": {"p": {"anyOf": [{"type": "object", "required": ["a"], "properties": {"a": {}}}, {"type": "object", "required": ["b"], "properties": {"b": {}}}]}}}`,
		instance: `{"p": {"b": 1}}`,
	}, {
		name:     "AnyOfConstraintStaysInItsBranch",
		schema:   `{"properties": {"p": {"anyOf": [{"type": "string", "maxLength": 1}, {"type": "string", "minLength": 3}]}}}`,
		instance: `{"p": "abcd"}`,
	}, {
		name:     "RootAllOfMerges",
		schema:   `{"type": "object", "properties": {"a": {"maxLength": 3}}, "allOf": [{"properties": {"a": {"type": "string"}, "b": {"type": "integer"}}, "required": ["a"]}]}`,
		instance: `{"a": "ab", "b": 2}`,
	}, {
		name:     "UnionPropertiesCombine",
		schema:   `{"properties": {"p": {"oneOf": [{"type": "object", "properties": {"kind": {"const": "file"}}}, {"type": "object", "properties": {"kind": {"const": "url"}}}]}}}`,
		instance: `{"p": {"kind": "url"}}`,
	}, {
		name:     "AllOfPropertiesCombine",
		schema:   `{"properties": {"p": {"properties": {"n": {"maximum": 5}}, "allOf": [{"properties": {"n": {"type": "integer"}}}]}}}`,
		instance: `{"p": {"n": 4}}`,
	}, {
		name:     "Draft07Tuple",
		schema:   `{"$schema": "http://json-schema.org/draft-07/schema#", "properties": {"t": {"type": "array", "items": [{"type": "string"}], "additionalItems": {"type": "integer"}}}}`,
		instance: `{"t": ["a", 1, 2]}`,
	}} {
		for _, family := range []forkmcpschema.Family{forkmcpschema.FamilyOpenAI, forkmcpschema.FamilyAnthropic, forkmcpschema.FamilyGoogle} {
			t.Run(fmt.Sprintf("%s/%s", tc.name, family), func(t *testing.T) {
				t.Parallel()

				var original map[string]any
				require.NoError(t, json.Unmarshal([]byte(tc.schema), &original))
				properties, required, err := forkmcpschema.Adapt(original, family)
				require.NoError(t, err)
				adapted := map[string]any{"type": "object", "properties": properties}
				if len(required) > 0 {
					adapted["required"] = required
				}
				requireValid(t, original, tc.instance)
				requireValid(t, adapted, tc.instance)
			})
		}
	}
}

// requireDialect checks that a converted copy holds no keyword its family
// rejects.
func requireDialect(t *testing.T, family forkmcpschema.Family, properties map[string]any) {
	t.Helper()
	allowedGemini := map[string]bool{
		"type": true, "format": true, "title": true, "description": true, "nullable": true,
		"enum": true, "properties": true, "required": true, "items": true, "pattern": true,
		"minimum": true, "maximum": true, "minLength": true, "maxLength": true,
		"minItems": true, "maxItems": true, "minProperties": true, "maxProperties": true,
	}
	var walk func(path string, node any)
	walk = func(path string, node any) {
		m, ok := node.(map[string]any)
		if !ok {
			return
		}
		for key, value := range m {
			at := path + "/" + key
			require.NotContains(t, []string{"$ref", "$defs", "definitions", "$schema", "$id"}, key, at)
			switch family {
			case forkmcpschema.FamilyAnthropic:
				require.NotContains(t, []string{"dependencies", "additionalItems"}, key, at)
				if key == "items" {
					_, isList := value.([]any)
					require.False(t, isList, "%s: 2020-12 items is one schema", at)
				}
				if key == "exclusiveMinimum" || key == "exclusiveMaximum" {
					require.IsType(t, float64(0), value, at)
				}
			case forkmcpschema.FamilyGoogle:
				require.True(t, allowedGemini[key], "%s: not in the Gemini subset", at)
				if key == "type" {
					require.IsType(t, "", value, at)
				}
			}
			switch key {
			case "enum", "const", "default", "examples", "required", "dependentRequired":
			case "properties", "patternProperties", "dependentSchemas":
				children, _ := value.(map[string]any)
				for name, child := range children {
					walk(at+"/"+name, child)
				}
			default:
				if list, ok := value.([]any); ok {
					for _, child := range list {
						walk(at, child)
					}
					continue
				}
				walk(at, value)
			}
		}
	}
	for name, property := range properties {
		walk("#/properties/"+name, property)
	}
}

func TestFamilyFor(t *testing.T) {
	t.Parallel()

	require.Equal(t, forkmcpschema.FamilyOpenAI, forkmcpschema.FamilyFor())
	require.Equal(t, forkmcpschema.FamilyOpenAI, forkmcpschema.FamilyFor("openai", "openai-compat", "openrouter"))
	require.Equal(t, forkmcpschema.FamilyAnthropic, forkmcpschema.FamilyFor("anthropic"))
	require.Equal(t, forkmcpschema.FamilyAnthropic, forkmcpschema.FamilyFor("openai-compat", " Bedrock "))
	require.Equal(t, forkmcpschema.FamilyGoogle, forkmcpschema.FamilyFor("anthropic", "google"))
}
