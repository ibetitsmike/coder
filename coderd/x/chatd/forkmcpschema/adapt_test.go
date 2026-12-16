package forkmcpschema_test

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"charm.land/fantasy/schema"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/x/chatd/forkmcpschema"
	"github.com/coder/coder/v2/testutil"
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
		name   string
		schema string
		// reading is the draft 2020-12 form of a draft-07 schema, which the
		// test validator cannot read. When set, it stands in for schema to
		// show that the original accepts instance.
		reading  string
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
	}, {
		name:     "EnumMixedNumbers",
		schema:   `{"properties": {"p": {"enum": [1, 1.5]}}}`,
		instance: `{"p": 1.5}`,
	}, {
		name:     "EnumWithNull",
		schema:   `{"properties": {"p": {"enum": [null, "x"]}}}`,
		instance: `{"p": null}`,
	}, {
		name:     "EnumMixedTypes",
		schema:   `{"properties": {"p": {"enum": ["a", 2]}}}`,
		instance: `{"p": 2}`,
	}, {
		name:     "UnionPropertyUnconstrainedInOtherBranch",
		schema:   `{"anyOf": [{"type": "object", "properties": {"value": {"type": "string"}}}, {"type": "object", "properties": {"other": {"type": "string"}}}]}`,
		instance: `{"value": 1, "other": "x"}`,
	}, {
		name:     "NestedUnionPropertyUnconstrainedInOtherBranch",
		schema:   `{"properties": {"p": {"oneOf": [{"type": "object", "properties": {"a": {"type": "string"}}, "required": ["a"]}, {"type": "object", "properties": {"b": {"type": "integer"}}, "required": ["b"]}]}}}`,
		instance: `{"p": {"a": 1, "b": 2}}`,
	}, {
		name:     "UnionBooleanBranch",
		schema:   `{"properties": {"p": {"anyOf": [{"type": "object", "properties": {"a": {"type": "string"}}}, true]}}}`,
		instance: `{"p": {"a": 1}}`,
	}, {
		name:     "UnionArrayItemsCombine",
		schema:   `{"properties": {"p": {"anyOf": [{"type": "array", "items": {"type": "string"}}, {"type": "array", "items": {"type": "integer"}}]}}}`,
		instance: `{"p": [1]}`,
	}, {
		name:     "UnionArrayItemsCombineFirstBranch",
		schema:   `{"properties": {"p": {"anyOf": [{"type": "array", "items": {"type": "string"}}, {"type": "array", "items": {"type": "integer"}}]}}}`,
		instance: `{"p": ["a"]}`,
	}, {
		name:     "UnionArrayObjectItemsCombine",
		schema:   `{"properties": {"p": {"anyOf": [{"type": "array", "items": {"type": "object", "properties": {"a": {"type": "string"}}}}, {"type": "array", "items": {"type": "object", "properties": {"b": {"type": "integer"}}}}]}}}`,
		instance: `{"p": [{"a": 1, "b": 2}]}`,
	}, {
		name:     "UnionArrayItemsUnconstrainedInOtherBranch",
		schema:   `{"properties": {"p": {"anyOf": [{"type": "array", "items": {"type": "string"}}, {"type": "array"}]}}}`,
		instance: `{"p": [1]}`,
	}, {
		name:     "UnionArrayItemsUntypedBranch",
		schema:   `{"properties": {"p": {"oneOf": [{"type": "array", "items": {"type": "string"}}, {"minItems": 2}]}}}`,
		instance: `{"p": [1, 2]}`,
	}, {
		name:     "UnionArrayItemsTupleBranch",
		schema:   `{"properties": {"p": {"anyOf": [{"type": "array", "items": {"type": "string"}}, {"type": "array", "prefixItems": [{"type": "integer"}]}]}}}`,
		instance: `{"p": [1, true]}`,
	}, {
		name:     "UnionNullInLaterTypeList",
		schema:   `{"properties": {"p": {"anyOf": [{"type": "string"}, {"type": ["string", "null"]}]}}}`,
		instance: `{"p": null}`,
	}, {
		name:     "UnionNullTypeBranch",
		schema:   `{"properties": {"p": {"oneOf": [{"type": "string"}, {"type": "null"}]}}}`,
		instance: `{"p": null}`,
	}, {
		name:     "UnionNullConstBranch",
		schema:   `{"properties": {"p": {"anyOf": [{"type": "string"}, {"const": null}]}}}`,
		instance: `{"p": null}`,
	}, {
		name:     "UnionNullEnumBranch",
		schema:   `{"properties": {"p": {"anyOf": [{"type": "string"}, {"enum": [null]}]}}}`,
		instance: `{"p": null}`,
	}, {
		name:     "UnionComposedNullBranch",
		schema:   `{"properties": {"p": {"anyOf": [{"type": "string"}, {"allOf": [{"type": "null"}]}]}}}`,
		instance: `{"p": null}`,
	}, {
		name:     "UnionComposedNullBranchFirst",
		schema:   `{"properties": {"p": {"oneOf": [{"allOf": [{"type": "null"}]}, {"type": "string"}]}}}`,
		instance: `{"p": "a"}`,
	}, {
		name:     "UnionNestedNullBranchFirst",
		schema:   `{"properties": {"p": {"anyOf": [{"anyOf": [{"allOf": [{"type": "null"}]}]}, {"type": "string"}]}}}`,
		instance: `{"p": null}`,
	}, {
		name:     "UnionEnumBranchesWithNull",
		schema:   `{"properties": {"p": {"anyOf": [{"enum": ["a"]}, {"const": null}]}}}`,
		instance: `{"p": "a"}`,
	}, {
		name:     "LegacyDependenciesUnderNot",
		schema:   `{"properties": {"p": {"not": {"dependencies": {"x": ["y"]}}}}}`,
		reading:  `{"properties": {"p": {"not": {"dependentRequired": {"x": ["y"]}}}}}`,
		instance: `{"p": {"x": 1}}`,
	}, {
		name:     "LegacyDependenciesUnderIf",
		schema:   `{"properties": {"p": {"if": {"dependencies": {"x": ["y"]}}, "then": {"required": ["z"]}}}}`,
		reading:  `{"properties": {"p": {"if": {"dependentRequired": {"x": ["y"]}}, "then": {"required": ["z"]}}}}`,
		instance: `{"p": {"x": 1}}`,
	}, {
		name:     "LegacyDependenciesUnderOneOf",
		schema:   `{"properties": {"p": {"oneOf": [{"dependencies": {"x": ["y"]}}, {"required": ["x"]}]}}}`,
		reading:  `{"properties": {"p": {"oneOf": [{"dependentRequired": {"x": ["y"]}}, {"required": ["x"]}]}}}`,
		instance: `{"p": {"x": 1}}`,
	}, {
		name:     "LegacyDependenciesUnderContains",
		schema:   `{"properties": {"p": {"type": "array", "contains": {"dependencies": {"x": ["y"]}}, "maxContains": 1}}}`,
		reading:  `{"properties": {"p": {"type": "array", "contains": {"dependentRequired": {"x": ["y"]}}, "maxContains": 1}}}`,
		instance: `{"p": [{"x": 1}, {}]}`,
	}, {
		name:     "LegacyDependenciesUnderIfWithUnevaluated",
		schema:   `{"properties": {"p": {"if": {"dependencies": {"x": ["y"]}}, "then": {"properties": {"z": {}}}, "unevaluatedProperties": false}}}`,
		reading:  `{"properties": {"p": {"if": {"dependentRequired": {"x": ["y"]}}, "then": {"properties": {"z": {}}}, "unevaluatedProperties": false}}}`,
		instance: `{"p": {"z": 1}}`,
	}, {
		name:     "LegacyDependenciesUnderAllOfWithUnevaluated",
		schema:   `{"properties": {"p": {"allOf": [{"if": {"dependencies": {"x": ["y"]}}, "then": {"properties": {"z": {}}}}], "unevaluatedProperties": false}}}`,
		reading:  `{"properties": {"p": {"allOf": [{"if": {"dependentRequired": {"x": ["y"]}}, "then": {"properties": {"z": {}}}}], "unevaluatedProperties": false}}}`,
		instance: `{"p": {"z": 1}}`,
	}} {
		families := []forkmcpschema.Family{forkmcpschema.FamilyOpenAI, forkmcpschema.FamilyAnthropic, forkmcpschema.FamilyGoogle}
		if tc.reading != "" {
			// OpenAI receives the draft-07 schema as is, which the test
			// validator cannot read either.
			families = families[1:]
		}
		for _, family := range families {
			for _, reversed := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/reversed=%t", tc.name, family, reversed), func(t *testing.T) {
					t.Parallel()

					var original map[string]any
					require.NoError(t, json.Unmarshal([]byte(tc.schema), &original))
					if reversed {
						reverseBranches(original)
					}
					properties, required, err := forkmcpschema.Adapt(original, family)
					require.NoError(t, err)
					adapted := map[string]any{"type": "object", "properties": properties}
					if len(required) > 0 {
						adapted["required"] = required
					}
					reading := original
					if tc.reading != "" {
						require.NoError(t, json.Unmarshal([]byte(tc.reading), &reading))
						if reversed {
							reverseBranches(reading)
						}
					}
					requireValid(t, reading, tc.instance)
					if family == forkmcpschema.FamilyGoogle {
						adapted = openAPINullable(adapted).(map[string]any)
					}
					requireValid(t, adapted, tc.instance)
				})
			}
		}
	}
}

// reverseBranches reverses every anyOf and oneOf branch list in value, so
// a case also runs with the branches in the other order.
func reverseBranches(value any) {
	switch v := value.(type) {
	case map[string]any:
		for keyword, child := range v {
			if list, ok := child.([]any); ok && (keyword == "anyOf" || keyword == "oneOf") {
				slices.Reverse(list)
			}
			reverseBranches(child)
		}
	case []any:
		for _, child := range v {
			reverseBranches(child)
		}
	}
}

// TestAdaptNestedUnionsStayLinear adapts a chain of nested unions that
// takes exponential work when each level flattens its branches twice.
func TestAdaptNestedUnionsStayLinear(t *testing.T) {
	t.Parallel()

	node := map[string]any{"type": "string"}
	for range 30 {
		node = map[string]any{"anyOf": []any{node, map[string]any{"type": "string", "enum": []any{"x"}}}}
	}
	ctx := testutil.Context(t, testutil.WaitShort)
	done := make(chan error, 1)
	go func() {
		_, _, err := forkmcpschema.Adapt(map[string]any{"properties": map[string]any{"p": node}}, forkmcpschema.FamilyGoogle)
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("adapting nested unions did not finish")
	}
}

// openAPINullable rewrites the Gemini nullable keyword, which JSON Schema
// validators ignore, into a union with null.
func openAPINullable(node any) any {
	m, ok := node.(map[string]any)
	if !ok {
		return node
	}
	out := map[string]any{}
	for key, value := range m {
		switch key {
		case "nullable":
		case "properties":
			children, _ := value.(map[string]any)
			converted := map[string]any{}
			for name, child := range children {
				converted[name] = openAPINullable(child)
			}
			out[key] = converted
		case "items":
			out[key] = openAPINullable(value)
		default:
			out[key] = value
		}
	}
	if nullable, _ := m["nullable"].(bool); nullable {
		return map[string]any{"anyOf": []any{out, map[string]any{"type": "null"}}}
	}
	return out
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

// TestAdaptGeminiShapeType pins the type a Gemini copy gives a schema that
// has properties, items or union values but no type. Gemini takes one type
// per schema and the fantasy converter reads a missing type as a string, so
// the shape keyword or the values pick the type.
func TestAdaptGeminiShapeType(t *testing.T) {
	t.Parallel()

	properties, _, err := forkmcpschema.Adapt(map[string]any{"properties": map[string]any{
		"o": map[string]any{"properties": map[string]any{"x": map[string]any{"type": "string"}}},
		"a": map[string]any{"items": map[string]any{"type": "string"}},
		// Gemini enums hold strings only, so a numeric union keeps the
		// type its values imply.
		"i": map[string]any{"anyOf": []any{map[string]any{"const": 1.0}, map[string]any{"const": 2.0}}},
		"n": map[string]any{"oneOf": []any{map[string]any{"enum": []any{1.0}}, map[string]any{"const": 1.5}, map[string]any{"const": nil}}},
		"b": map[string]any{"anyOf": []any{map[string]any{"const": true}, map[string]any{"const": false}}},
	}}, forkmcpschema.FamilyGoogle)
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"o": map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "string"}}},
		"a": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"i": map[string]any{"type": "integer"},
		"n": map[string]any{"type": "number", "nullable": true},
		"b": map[string]any{"type": "boolean"},
	}, properties)
}
