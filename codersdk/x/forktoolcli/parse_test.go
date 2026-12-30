package forktoolcli_test

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli"
)

// testSchema has a field of every shape the parser handles, plus fields
// whose names collide with coder tool flags or cannot be flags.
const testSchema = `{
	"type": "object",
	"required": ["query"],
	"$defs": {
		"Mode": {"type": "string", "enum": ["fast", "deep"]},
		"Loop": {"$ref": "#/$defs/Loop"}
	},
	"properties": {
		"query":    {"type": "string", "description": "What to search for."},
		"limit":    {"type": "integer"},
		"ratio":    {"type": ["number", "null"]},
		"verbose":  {"type": "boolean"},
		"no-cache": {"type": "string"},
		"cache":    {"type": "boolean"},
		"tags":     {"type": "array", "items": {"type": "string"}},
		"ids":      {"type": "array", "items": {"anyOf": [{"type": "integer"}, {"type": "null"}]}},
		"mode":     {"$ref": "#/$defs/Mode"},
		"after":    {"anyOf": [{"type": "string"}, {"type": "null"}]},
		"filter":   {"type": "object"},
		"rows":     {"type": "array", "items": {"type": "object"}},
		"either":   {"type": ["string", "integer"]},
		"anything": {},
		"loop":     {"$ref": "#/$defs/Loop"},
		"output":   {"type": "string"},
		"json":     {"type": "boolean"},
		"-dash":    {"type": "string"},
		"a=b":      {"type": "string"},
		"two words": {"type": "string"}
	}
}`

func TestSchemaFlags(t *testing.T) {
	t.Parallel()
	flags, err := forktoolcli.SchemaFlags(json.RawMessage(testSchema))
	require.NoError(t, err)
	byName := map[string]forktoolcli.Flag{}
	names := make([]string, 0, len(flags))
	for _, flag := range flags {
		byName[flag.Name] = flag
		names = append(names, flag.Name)
	}
	require.IsIncreasing(t, names)

	for name, want := range map[string]struct {
		typ      forktoolcli.FlagType
		repeated bool
	}{
		"query":    {typ: forktoolcli.FlagString},
		"limit":    {typ: forktoolcli.FlagInteger},
		"ratio":    {typ: forktoolcli.FlagNumber},
		"verbose":  {typ: forktoolcli.FlagBoolean},
		"tags":     {typ: forktoolcli.FlagString, repeated: true},
		"ids":      {typ: forktoolcli.FlagInteger, repeated: true},
		"mode":     {typ: forktoolcli.FlagString},
		"after":    {typ: forktoolcli.FlagString},
		"filter":   {typ: forktoolcli.FlagJSON},
		"rows":     {typ: forktoolcli.FlagJSON},
		"either":   {typ: forktoolcli.FlagJSON},
		"anything": {typ: forktoolcli.FlagJSON},
		"loop":     {typ: forktoolcli.FlagJSON},
	} {
		require.Equal(t, want.typ, byName[name].Type, name)
		require.Equal(t, want.repeated, byName[name].Repeated, name)
		require.Empty(t, byName[name].JSONOnly, name)
	}
	require.True(t, byName["query"].Required)
	require.Equal(t, "What to search for.", byName["query"].Description)
	require.Equal(t, []string{"fast", "deep"}, byName["mode"].Enum)
	for _, name := range []string{"output", "json", "-dash", "a=b", "two words", "no-cache"} {
		require.NotEmpty(t, byName[name].JSONOnly, name)
	}

	_, err = forktoolcli.SchemaFlags(json.RawMessage(`{"type":"string"}`))
	require.Error(t, err)
	flags, err = forktoolcli.SchemaFlags(nil)
	require.NoError(t, err)
	require.Empty(t, flags)
}

func TestParseInvocation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		args []string
		want forktoolcli.Invocation
	}{
		{args: nil, want: forktoolcli.Invocation{Kind: forktoolcli.KindHelp}},
		{args: []string{"--help"}, want: forktoolcli.Invocation{Kind: forktoolcli.KindHelp, Args: []string{}}},
		{args: []string{"list", "--output", "json"}, want: forktoolcli.Invocation{Kind: forktoolcli.KindList, Args: []string{"--output", "json"}}},
		{args: []string{"whoami"}, want: forktoolcli.Invocation{Kind: forktoolcli.KindWhoami, Args: []string{}}},
		{args: []string{"read_file", "--path", "a"}, want: forktoolcli.Invocation{Kind: forktoolcli.KindTool, Tool: "read_file", Args: []string{"--path", "a"}}},
		{args: []string{"help", "read_file"}, want: forktoolcli.Invocation{Kind: forktoolcli.KindTool, Tool: "read_file", Args: []string{"--help"}}},
	} {
		got, err := forktoolcli.ParseInvocation(tc.args)
		require.NoError(t, err, tc.args)
		require.Equal(t, tc.want, got, tc.args)
	}

	_, err := forktoolcli.ParseInvocation([]string{"--output", "json", "list"})
	requireCode(t, err, forkclitool.ErrorUsage)
}

func TestParseOptions(t *testing.T) {
	t.Parallel()
	options, err := forktoolcli.ParseOptions([]string{"--output=json"})
	require.NoError(t, err)
	require.Equal(t, forktoolcli.OutputJSON, options.Output)

	for _, args := range [][]string{{"--output", "yaml"}, {"--output"}, {"--no-attach"}, {"--json", "{}"}, {"extra"}} {
		_, err := forktoolcli.ParseOptions(args)
		requireCode(t, err, forkclitool.ErrorUsage)
	}
}

func requireCode(t *testing.T, err error, code forkclitool.ErrorCode) {
	t.Helper()
	cerr := contractError(t, err)
	require.Equal(t, code, cerr.Code, cerr.Message)
}

func TestParseCall(t *testing.T) {
	t.Parallel()
	schema := json.RawMessage(testSchema)

	t.Run("Flags", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			args []string
			want string
		}{
			{name: "Empty", args: nil, want: `{}`},
			{name: "QuotedString", args: []string{"--query", `say "hi" & <bye>`}, want: `{"query":"say \"hi\" & <bye>"}`},
			{name: "InlineValue", args: []string{"--query=a=b"}, want: `{"query":"a=b"}`},
			{name: "DashValue", args: []string{"--query", "--help-me", "--limit", "-5"}, want: `{"query":"--help-me","limit":-5}`},
			{name: "Number", args: []string{"--ratio", "1.5e3"}, want: `{"ratio":1.5e3}`},
			{name: "BooleanBare", args: []string{"--verbose"}, want: `{"verbose":true}`},
			{name: "BooleanValue", args: []string{"--verbose", "false"}, want: `{"verbose":false}`},
			{name: "BooleanInline", args: []string{"--verbose=false"}, want: `{"verbose":false}`},
			{name: "Negation", args: []string{"--no-verbose"}, want: `{"verbose":false}`},
			{name: "NegatedFieldThroughJSON", args: []string{"--json", `{"no-cache":"x"}`, "--cache"}, want: `{"no-cache":"x","cache":true}`},
			{name: "Repeated", args: []string{"--tags", "a", "--tags", "b c", "--ids", "1", "--ids", "2"}, want: `{"tags":["a","b c"],"ids":[1,2]}`},
			{name: "JSONField", args: []string{"--filter", `{"a":[1,{"b":null}]}`, "--anything", "7"}, want: `{"filter":{"a":[1,{"b":null}]},"anything":7}`},
			{name: "UnionTakesJSON", args: []string{"--either", `"x"`}, want: `{"either":"x"}`},
			{name: "JSONInline", args: []string{"--json", `{"query":"a","output":"o","-dash":1,"rows":[{}]}`}, want: `{"query":"a","output":"o","-dash":1,"rows":[{}]}`},
			{name: "FlagsOverrideJSON", args: []string{"--json", `{"query":"a","limit":1}`, "--query", "b"}, want: `{"query":"b","limit":1}`},
		} {
			call, err := forktoolcli.ParseCall(schema, tc.args, forktoolcli.Inputs{})
			require.NoError(t, err, tc.name)
			require.JSONEq(t, tc.want, string(call.Input), tc.name)
			require.Equal(t, forktoolcli.OutputText, call.Output, tc.name)
		}
	})

	t.Run("Options", func(t *testing.T) {
		t.Parallel()
		call, err := forktoolcli.ParseCall(schema, []string{"--output", "json", "--no-attach", "--query", "a"}, forktoolcli.Inputs{})
		require.NoError(t, err)
		require.Equal(t, forktoolcli.OutputJSON, call.Output)
		require.True(t, call.NoAttach)
		require.JSONEq(t, `{"query":"a"}`, string(call.Input))
	})

	t.Run("UsageErrors", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			args []string
			want string
		}{
			{name: "Positional", args: []string{"a"}, want: "unexpected argument"},
			{name: "ShortFlag", args: []string{"-q", "a"}, want: "unexpected argument"},
			{name: "Unknown", args: []string{"--nope", "1"}, want: "unknown flag --nope"},
			{name: "MissingValue", args: []string{"--query"}, want: "needs a value"},
			{name: "RepeatedScalar", args: []string{"--query", "a", "--query", "b"}, want: "more than once"},
			{name: "Integer", args: []string{"--limit", "1.5"}, want: "must be an integer"},
			{name: "Number", args: []string{"--ratio", "NaN"}, want: "must be a number"},
			{name: "Boolean", args: []string{"--verbose=yes"}, want: "true or false"},
			{name: "NegationValue", args: []string{"--no-verbose=true"}, want: "takes no value"},
			{name: "AmbiguousNegation", args: []string{"--no-cache"}, want: `"no-cache" is set only through --json, because --no-cache negates --cache`},
			{name: "AmbiguousNegationValue", args: []string{"--no-cache=x"}, want: "only through --json"},
			{name: "RepeatedElement", args: []string{"--ids", "x"}, want: "must be an integer"},
			{name: "BadJSONField", args: []string{"--filter", "{"}, want: "not valid JSON"},
			{name: "ReservedProperty", args: []string{"--output", "o"}, want: "--output must be text or json"},
			{name: "UnflaggableName", args: []string{"--two words", "x"}, want: "cannot be a flag"},
			{name: "InvalidUTF8", args: []string{"--query", "\xff"}, want: "UTF-8"},
			{name: "JSONMalformed", args: []string{"--json", `{"query":`}, want: "must hold a JSON object"},
			{name: "JSONNotObject", args: []string{"--json", `["a"]`}, want: "must hold a JSON object"},
			{name: "JSONNull", args: []string{"--json", `null`}, want: "must hold a JSON object"},
			{name: "JSONTrailing", args: []string{"--json", `{} {}`}, want: "data after"},
			{name: "JSONEmpty", args: []string{"--json", " "}, want: "empty"},
			{name: "JSONEmptyArgument", args: []string{"--json", ""}, want: "--json is empty"},
			{name: "JSONEmptyInline", args: []string{"--json=", "--limit", "1"}, want: "--json is empty"},
			{name: "JSONFieldInvalidUTF8", args: []string{"--filter", "{\"a\":\"\xff\"}"}, want: "--filter is not valid UTF-8"},
			{name: "JSONInvalidUTF8", args: []string{"--json", "{\"query\":\"\xff\"}"}, want: "--json is not valid UTF-8"},
			{name: "JSONTwice", args: []string{"--json", "{}", "--json", "{}"}, want: "more than once"},
			{name: "NoAttachValue", args: []string{"--no-attach=false"}, want: "takes no value"},
		} {
			_, err := forktoolcli.ParseCall(schema, tc.args, forktoolcli.Inputs{})
			requireCode(t, err, forkclitool.ErrorUsage)
			require.ErrorContains(t, err, tc.want, tc.name)
		}
	})

	t.Run("HelpReadsNothing", func(t *testing.T) {
		t.Parallel()
		in := forktoolcli.Inputs{
			Stdin: iotest.ErrReader(io.ErrUnexpectedEOF),
			Open: func(string) (io.ReadCloser, error) {
				t.Error("help opened a file")
				return nil, os.ErrNotExist
			},
		}
		for _, args := range [][]string{{"--help", "--json", "-"}, {"--json", "@x", "-h"}, {"--nope", "--help", "--output", "json"}} {
			call, err := forktoolcli.ParseCall(schema, args, in)
			require.NoError(t, err, args)
			require.True(t, call.Help, args)
			require.Nil(t, call.Input, args)
		}
	})

	t.Run("Stdin", func(t *testing.T) {
		t.Parallel()
		in := forktoolcli.Inputs{Stdin: strings.NewReader(`{"query":"from stdin","limit":2}` + "\n"), MaxBytes: 1024}
		call, err := forktoolcli.ParseCall(schema, []string{"--json", "-", "--limit", "3"}, in)
		require.NoError(t, err)
		require.JSONEq(t, `{"query":"from stdin","limit":3}`, string(call.Input))

		_, err = forktoolcli.ParseCall(schema, []string{"--json", "-"}, forktoolcli.Inputs{Stdin: strings.NewReader(""), MaxBytes: 1024})
		requireCode(t, err, forkclitool.ErrorUsage)
		require.ErrorContains(t, err, "stdin is empty")

		big := forktoolcli.Inputs{Stdin: strings.NewReader(`{"query":"` + strings.Repeat("a", 64) + `"}`), MaxBytes: 32}
		_, err = forktoolcli.ParseCall(schema, []string{"--json", "-"}, big)
		requireCode(t, err, forkclitool.ErrorTooLarge)

		_, err = forktoolcli.ParseCall(schema, []string{"--json", "-"}, forktoolcli.Inputs{Stdin: iotest.ErrReader(io.ErrClosedPipe), MaxBytes: 1024})
		requireCode(t, err, forkclitool.ErrorToolFailed)
	})

	t.Run("InlineBounded", func(t *testing.T) {
		t.Parallel()
		inline := `{"query":"` + strings.Repeat("a", 64) + `"}`
		_, err := forktoolcli.ParseCall(schema, []string{"--json", inline}, forktoolcli.Inputs{MaxBytes: 32})
		requireCode(t, err, forkclitool.ErrorTooLarge)
		call, err := forktoolcli.ParseCall(schema, []string{"--json", inline}, forktoolcli.Inputs{MaxBytes: int64(len(inline))})
		require.NoError(t, err)
		require.JSONEq(t, inline, string(call.Input))
	})

	t.Run("File", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "in.json"), []byte(`{"query":"from file"}`), 0o600))
		in := forktoolcli.Inputs{
			Open:     func(name string) (io.ReadCloser, error) { return os.Open(filepath.Join(dir, name)) },
			MaxBytes: 1024,
		}
		call, err := forktoolcli.ParseCall(schema, []string{"--json", "@in.json", "--verbose"}, in)
		require.NoError(t, err)
		require.JSONEq(t, `{"query":"from file","verbose":true}`, string(call.Input))

		_, err = forktoolcli.ParseCall(schema, []string{"--json", "@missing.json"}, in)
		requireCode(t, err, forkclitool.ErrorUsage)
		require.ErrorContains(t, err, "missing.json")
	})

	t.Run("RestrictedDeniesHostInput", func(t *testing.T) {
		t.Parallel()
		for _, source := range []string{"-", "@in.json"} {
			_, err := forktoolcli.ParseCall(schema, []string{"--json", source}, forktoolcli.Inputs{})
			requireCode(t, err, forkclitool.ErrorUsage)
			require.ErrorContains(t, err, "not available here")
		}
		// Flag values are literal, so @ and - never reach the host.
		call, err := forktoolcli.ParseCall(schema, []string{"--query", "@in.json", "--filter", `"-"`}, forktoolcli.Inputs{})
		require.NoError(t, err)
		require.JSONEq(t, `{"query":"@in.json","filter":"-"}`, string(call.Input))
	})

	t.Run("BadSchema", func(t *testing.T) {
		t.Parallel()
		_, err := forktoolcli.ParseCall(json.RawMessage(`{"type":"array"}`), nil, forktoolcli.Inputs{})
		requireCode(t, err, forkclitool.ErrorInternal)
	})
}
