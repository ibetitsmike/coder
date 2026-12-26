package chatd

import (
	"fmt"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/testutil"
)

// TestForkSchemaErrorText checks inputs that validateBuiltinToolInput
// refuses. The text names what the schema expects, never holds the secret of
// the input, and fits the journal.
func TestForkSchemaErrorText(t *testing.T) {
	t.Parallel()
	const private = "sk-live-4242"
	str := map[string]any{"type": "string"}
	object := func(required []string, properties map[string]any) map[string]any {
		return map[string]any{"type": "object", "required": required, "properties": properties, "additionalProperties": false}
	}
	long := make([]string, 200)
	for i := range long {
		long[i] = fmt.Sprintf("value%03d", i)
	}
	properties := map[string]any{
		"prompt":    str,
		"isolation": map[string]any{"type": "string", "enum": []string{"shared", "worktree", "workspace"}},
		"long":      map[string]any{"type": "string", "enum": long},
		"wide":      map[string]any{"type": "string", "enum": []string{"x" + strings.Repeat("é", 2000)}},
		"count":     map[string]any{"type": "integer", "minimum": 1, "maximum": 9},
		"labels":    map[string]any{"type": "object", "properties": map[string]any{"*": str}},
		"nullable":  map[string]any{"type": []string{"array", "null"}, "items": str},
		"odd":       map[string]any{"type": "string", "pattern": "^a$"},
		"questions": map[string]any{"type": "array", "maxItems": 2, "items": object([]string{"header"}, map[string]any{
			"header":  str,
			"options": map[string]any{"type": "array", "minItems": 2, "items": str},
		})},
		"agent": map[string]any{"anyOf": []any{
			object([]string{"id"}, map[string]any{"id": map[string]any{"type": "string", "enum": []string{"claude"}}}),
			object([]string{"id"}, map[string]any{"id": map[string]any{"type": "string", "enum": []string{"codex"}}, "model": str}),
		}},
		"either": map[string]any{"type": "object", "properties": map[string]any{"text": str, "secret": map[string]any{"type": "boolean"}}, "anyOf": []any{
			map[string]any{"required": []string{"text"}},
			map[string]any{"required": []string{"secret"}, "properties": map[string]any{"secret": map[string]any{"const": true}}},
		}},
	}
	tool := newForkCLITestTool("spawn_agent")
	tool.params, tool.required = properties, []string{"prompt"}
	env := turnEnvironment{Tools: []fantasy.AgentTool{tool}, BuiltinToolNames: map[string]bool{"spawn_agent": true}}

	for _, tc := range []struct{ name, input, want string }{
		{"WrongType", `{"prompt":4242}`, "prompt must be a string"},
		{"WrongTypes", `{"prompt":"x","nullable":"sk-live-4242"}`, "nullable must be an array or null"},
		{"NotInteger", `{"prompt":"x","count":1.5}`, "count must be an integer"},
		{"Enum", `{"prompt":"x","isolation":"sk-live-4242"}`, "isolation must be one of shared, worktree, workspace"},
		{"LongEnum", `{"prompt":"x","long":"sk-live-4242"}`, "long must be one of " + strings.Join(long[:16], ", ") + " and 184 more"},
		{"WideEnum", `{"prompt":"x","wide":"sk-live-4242"}`, "wide must be one of x" + strings.Repeat("é", 109) + "..."},
		{"Minimum", `{"prompt":"x","count":0}`, "count must be at least 1"},
		{"Maximum", `{"prompt":"x","count":4242}`, "count must be at most 9"},
		{"MissingRequired", `{}`, "prompt is required"},
		{"NotObject", `"sk-live-4242"`, "the input must be an object"},
		{
			"MissingAndUnknownField", `{"sk-live-4242":"x"}`,
			"prompt is required; the input has an unknown field, the known fields are agent, count, either, isolation, labels, long, nullable, odd, prompt, questions, wide",
		},
		{
			"NestedUnknownField", `{"prompt":"x","questions":[{"header":"a","sk-live-4242":1}]}`,
			"questions[0] has an unknown field, the known fields are header, options",
		},
		{"FieldCase", `{"Prompt":"sk-live-4242","prompt":"x"}`, "prompt is spelled in another case"},
		{"RepeatedField", `{"prompt":"sk-live-4242","prompt":"x"}`, "a field is repeated"},
		{"MapEntry", `{"prompt":"x","labels":{"sk-live-4242":1}}`, "labels.* must be a string"},
		{"NestedType", `{"prompt":"x","questions":[{"header":"a"},{"header":"a","options":"sk-live-4242"}]}`, "questions[1].options must be an array"},
		{"NestedItem", `{"prompt":"x","questions":[{"header":"a","options":["a",4242]}]}`, "questions[0].options[1] must be a string"},
		{"TooFewItems", `{"prompt":"x","questions":[{"header":"a","options":[]}]}`, "questions[0].options must have 2 or more items"},
		{"TooManyItems", `{"prompt":"x","questions":[{"header":"a"},{"header":"a"},{"header":"a"}]}`, "questions must have 2 or fewer items"},
		{"TwoErrors", `{"prompt":5,"isolation":"sk-live-4242"}`, "isolation must be one of shared, worktree, workspace; prompt must be a string"},
		{
			"ManyErrors", `{"prompt":5,"isolation":5,"long":5,"count":"sk-live-4242","odd":5}`,
			"count must be an integer; isolation must be a string; long must be a string; and 2 more",
		},
		{"UnionKind", `{"prompt":"x","agent":{"id":"sk-live-4242"}}`, "agent.id must be one of claude, codex"},
		{"UnionBranch", `{"prompt":"x","agent":{"id":"codex","model":4242}}`, "agent.model must be a string"},
		{"UnionAlternatives", `{"prompt":"x","either":{}}`, "either.text is required, or either.secret is required"},
		// A branch does not list every allowed field, so it gives no hint.
		{"UnionAllowedField", `{"prompt":"x","either":{"other":1}}`, "either.text is required, or either.secret is required"},
		// The walk does not know pattern, so the text names no field.
		{"NoFault", `{"prompt":"x","odd":"sk-live-4242"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Error(t, validateBuiltinToolInput(env, "spawn_agent", []byte(tc.input)))
			text := forkSchemaErrorText(env, "spawn_agent", []byte(tc.input))
			want := "spawn_agent input does not match its schema"
			if tc.want != "" {
				want += ": " + tc.want
			}
			require.Equal(t, want+"; run coder tool spawn_agent --help", text)
			require.NotContains(t, text, private)
			require.NotContains(t, text, "4242")
		})
	}

	// Names of the schema fill every fault up to its bound.
	t.Run("Bounds", func(t *testing.T) {
		t.Parallel()
		wide := newForkCLITestTool("spawn_agent")
		wide.params = map[string]any{}
		for i := range 9 {
			name := fmt.Sprint(i, strings.Repeat("n", 500))
			wide.params[name], wide.required = str, append(wide.required, name)
		}
		text := forkSchemaErrorText(turnEnvironment{Tools: []fantasy.AgentTool{wide}}, "spawn_agent", []byte(`{}`))
		require.Contains(t, text, "...; and 6 more; run coder tool")
		require.Less(t, len(text), 1024)
	})
}

// TestForkSchemaErrorTextLargeArray checks that many wrong items, each with a
// path of its own, cost no more than a walk of the input.
func TestForkSchemaErrorTextLargeArray(t *testing.T) {
	t.Parallel()
	const items = 200000
	wrong := strings.Repeat("1,", items-1) + "1"
	kind := func(name string) map[string]any {
		return map[string]any{
			"type": "object", "required": []string{"id"},
			"properties": map[string]any{"id": map[string]any{"type": "string", "enum": []string{name}}},
		}
	}
	array := func(items map[string]any) map[string]any { return map[string]any{"type": "array", "items": items} }
	union := map[string]any{"anyOf": []any{kind("a"), kind("b"), kind("c"), kind("d")}}
	for _, tc := range []struct {
		name  string
		edits map[string]any
		input string
		want  string
	}{
		{
			"Items", array(map[string]any{"type": "object"}), wrong,
			"edits[0] must be an object; edits[1] must be an object; edits[2] must be an object; and more",
		},
		{
			"UnionItems", array(union), strings.Repeat(`{"id":"x"},`, items-1) + `{"id":"x"}`,
			"edits[0].id must be one of a, b, c, d; edits[1].id must be one of a, b, c, d; edits[2].id must be one of a, b, c, d; and more",
		},
		{
			"UnionItemsLastWrong", array(union), strings.Repeat(`{"id":"d"},`, items-1) + `{"id":"x"}`,
			"edits[199999].id must be one of a, b, c, d",
		},
		{
			"UnionOfArrays",
			map[string]any{"anyOf": []any{array(kind("a")), array(union)}},
			wrong,
			"edits matches none of its accepted forms",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tool := newForkCLITestTool("edit_files")
			tool.params = map[string]any{"edits": tc.edits}
			env := turnEnvironment{Tools: []fantasy.AgentTool{tool}}
			text := make(chan string, 1)
			go func() { text <- forkSchemaErrorText(env, "edit_files", []byte(`{"edits":[`+tc.input+`]}`)) }()
			got := testutil.RequireReceive(testutil.Context(t, testutil.WaitShort), t, text)
			require.Equal(t, "edit_files input does not match its schema: "+tc.want+"; run coder tool edit_files --help", got)
		})
	}

	// Entries of a map share one path, so the limit counts them too.
	t.Run("MapEntries", func(t *testing.T) {
		t.Parallel()
		properties := map[string]any{"labels": map[string]any{"type": "object", "properties": map[string]any{"*": map[string]any{"type": "string"}}}}
		var entries []string
		for i := range 2 * forkSchemaMaxWalkFaults {
			entries = append(entries, fmt.Sprintf(`"k%d":1`, i))
		}
		tool := newForkCLITestTool("edit_files")
		tool.params = properties
		text := forkSchemaErrorText(turnEnvironment{Tools: []fantasy.AgentTool{tool}}, "edit_files", []byte(`{"labels":{`+strings.Join(entries, ",")+`}}`))
		require.Equal(t, "edit_files input does not match its schema: labels.* must be a string; and more; run coder tool edit_files --help", text)
	})

	t.Run("WalkStops", func(t *testing.T) {
		t.Parallel()
		str := &jsonschema.Schema{Type: "string"}
		list, entries := make([]any, 2*forkSchemaMaxWalkFaults), map[string]any{}
		for i := range list {
			entries[fmt.Sprint(i)] = nil
		}
		require.Len(t, forkSchemaFaults(&jsonschema.Schema{Items: str}, list, "a"), forkSchemaMaxWalkFaults)
		require.Len(t, forkSchemaFaults(&jsonschema.Schema{AdditionalProperties: str}, entries, "a"), forkSchemaMaxWalkFaults)
	})
}
