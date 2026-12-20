package forkclicommand_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/x/chatd/forkclicommand"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli"
)

const restrictedSchema = `{
	"type": "object",
	"required": ["name"],
	"properties": {
		"name":     {"type": "string"},
		"count":    {"type": "integer"},
		"ratio":    {"type": "number"},
		"verbose":  {"type": "boolean"},
		"tags":     {"type": "array", "items": {"type": "string"}},
		"metadata": {"type": "object"},
		"two words": {"type": "string"}
	}
}`

// TestParseInvocationMatchesCLI checks that a command finds the same
// subcommand, tool and options as the CLI does with the argv bash passes.
func TestParseInvocationMatchesCLI(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		command string
		argv    []string
		want    forktoolcli.Invocation
	}{
		{"Bare", "coder tool", []string{}, forktoolcli.Invocation{Kind: forktoolcli.KindHelp}},
		{"HelpFlag", "coder tool --help", []string{"--help"}, forktoolcli.Invocation{Kind: forktoolcli.KindHelp, Args: []string{}}},
		{"HelpShort", "coder tool -h", []string{"-h"}, forktoolcli.Invocation{Kind: forktoolcli.KindHelp, Args: []string{}}},
		{"HelpSubcommand", "coder tool help", []string{"help"}, forktoolcli.Invocation{Kind: forktoolcli.KindHelp, Args: []string{}}},
		{
			"HelpTopic", "coder tool help create_workspace", []string{"help", "create_workspace"},
			forktoolcli.Invocation{Kind: forktoolcli.KindTool, Tool: "create_workspace", Args: []string{"--help"}},
		},
		{
			"List", `coder tool list --output 'json'`, []string{"list", "--output", "json"},
			forktoolcli.Invocation{Kind: forktoolcli.KindList, Args: []string{"--output", "json"}},
		},
		{
			"Whoami", "coder tool whoami --output=text", []string{"whoami", "--output=text"},
			forktoolcli.Invocation{Kind: forktoolcli.KindWhoami, Args: []string{"--output=text"}},
		},
		{
			"Tool", `coder tool "create_workspace" --name dev`, []string{"create_workspace", "--name", "dev"},
			forktoolcli.Invocation{Kind: forktoolcli.KindTool, Tool: "create_workspace", Args: []string{"--name", "dev"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args, err := forkclicommand.Parse(tc.command)
			require.NoError(t, err)
			require.Equal(t, tc.argv, args)

			got, err := forkclicommand.ParseInvocation(tc.command)
			require.NoError(t, err)
			cli, err := forktoolcli.ParseInvocation(tc.argv)
			require.NoError(t, err)
			require.Equal(t, cli, got)
			require.Equal(t, tc.want.Kind, got.Kind)
			require.Equal(t, tc.want.Tool, got.Tool)
			require.ElementsMatch(t, tc.want.Args, got.Args)

			if got.Kind != forktoolcli.KindTool {
				options, err := forktoolcli.ParseOptions(got.Args)
				require.NoError(t, err)
				cliOptions, err := forktoolcli.ParseOptions(cli.Args)
				require.NoError(t, err)
				require.Equal(t, cliOptions, options)
			}
		})
	}

	t.Run("OptionsOutput", func(t *testing.T) {
		t.Parallel()
		invocation, err := forkclicommand.ParseInvocation("coder tool list --output json")
		require.NoError(t, err)
		options, err := forktoolcli.ParseOptions(invocation.Args)
		require.NoError(t, err)
		require.Equal(t, forktoolcli.OutputJSON, options.Output)
	})
}

// TestParseCallMatchesCLI checks that a tool command yields the same call as
// the CLI does with the argv bash passes and no host input.
func TestParseCallMatchesCLI(t *testing.T) {
	t.Parallel()
	schema := json.RawMessage(restrictedSchema)

	for _, tc := range []struct {
		name    string
		command string
		argv    []string
		// input is the expected JSON object, unless the call shows help.
		input string
		help  bool
	}{
		{
			"LiteralFlags",
			"coder tool make --name dev --count 3 --ratio=0.5 --verbose --tags a --tags 'b c'",
			[]string{"make", "--name", "dev", "--count", "3", "--ratio=0.5", "--verbose", "--tags", "a", "--tags", "b c"},
			`{"count":3,"name":"dev","ratio":0.5,"tags":["a","b c"],"verbose":true}`, false,
		},
		{
			"NegatedBoolean", "coder tool make --name dev --no-verbose",
			[]string{"make", "--name", "dev", "--no-verbose"},
			`{"name":"dev","verbose":false}`, false,
		},
		{
			"QuotedObjectFlag", `coder tool make --name dev --metadata '{"env": "prod"}'`,
			[]string{"make", "--name", "dev", "--metadata", `{"env": "prod"}`},
			`{"metadata":{"env":"prod"},"name":"dev"}`, false,
		},
		{
			"SingleQuotedJSON", `coder tool make --json '{"name":"dev box","two words":"$HOME *"}'`,
			[]string{"make", "--json", `{"name":"dev box","two words":"$HOME *"}`},
			`{"name":"dev box","two words":"$HOME *"}`, false,
		},
		{
			"DoubleQuotedJSON", `coder tool make --json "{\"name\":\"a\\\\b\",\"two words\":\"one\ntwo \$5\"}"`,
			[]string{"make", "--json", `{"name":"a\\b","two words":"one\ntwo $5"}`},
			"{\"name\":\"a\\\\b\",\"two words\":\"one\\ntwo $5\"}", false,
		},
		{
			"InlineJSONEquals", `coder tool make --json='{"name":"dev"}' --count 2`,
			[]string{"make", `--json={"name":"dev"}`, "--count", "2"},
			`{"count":2,"name":"dev"}`, false,
		},
		{
			"FlagsOverrideJSON", `coder tool make --json '{"name":"a","count":1}' --name b`,
			[]string{"make", "--json", `{"name":"a","count":1}`, "--name", "b"},
			`{"count":1,"name":"b"}`, false,
		},
		{
			"DashIsAValue", "coder tool make --name -",
			[]string{"make", "--name", "-"},
			`{"name":"-"}`, false,
		},
		{
			"AtIsAValue", "coder tool make --name @in.json",
			[]string{"make", "--name", "@in.json"},
			`{"name":"@in.json"}`, false,
		},
		{"ToolHelp", "coder tool make --help", []string{"make", "--help"}, "", true},
		{"HelpTopic", "coder tool help make", []string{"help", "make"}, "", true},
		{
			// Help never reads input, so it works even with a refused source.
			"HelpIgnoresSource", "coder tool make --json - -h",
			[]string{"make", "--json", "-", "-h"}, "", true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args, err := forkclicommand.Parse(tc.command)
			require.NoError(t, err)
			require.Equal(t, tc.argv, args)

			invocation, err := forkclicommand.ParseInvocation(tc.command)
			require.NoError(t, err)
			call, err := forkclicommand.ParseCall(schema, invocation)
			require.NoError(t, err)

			cliInvocation, err := forktoolcli.ParseInvocation(tc.argv)
			require.NoError(t, err)
			cliCall, err := forktoolcli.ParseCall(schema, cliInvocation.Args, forktoolcli.Inputs{})
			require.NoError(t, err)
			require.Equal(t, cliCall, call)

			require.Equal(t, tc.help, call.Help)
			if tc.help {
				require.Nil(t, call.Input)
				return
			}
			require.JSONEq(t, tc.input, string(call.Input))
		})
	}

	t.Run("Options", func(t *testing.T) {
		t.Parallel()
		invocation, err := forkclicommand.ParseInvocation("coder tool make --output json --no-attach --name dev")
		require.NoError(t, err)
		call, err := forkclicommand.ParseCall(schema, invocation)
		require.NoError(t, err)
		require.Equal(t, forktoolcli.OutputJSON, call.Output)
		require.True(t, call.NoAttach)
	})
}

// TestParseCallRefusesHostInput checks that --json never reads stdin or a
// file, and that the refusal does not echo the source.
func TestParseCallRefusesHostInput(t *testing.T) {
	t.Parallel()
	schema := json.RawMessage(restrictedSchema)

	for _, tc := range []struct {
		name    string
		command string
		want    string
	}{
		{"Stdin", "coder tool make --json -", "stdin cannot be read"},
		{"StdinEquals", "coder tool make --json=-", "stdin cannot be read"},
		{"StdinWithFlags", "coder tool make --name dev --json -", "stdin cannot be read"},
		{"File", "coder tool make --json @secret-input.json", "files cannot be read"},
		{"FileEquals", "coder tool make --json=@/etc/secret-path", "files cannot be read"},
		{"QuotedFile", `coder tool make --json '@/etc/secret-path'`, "files cannot be read"},
		{"BareAt", "coder tool make --json @", "files cannot be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			invocation, err := forkclicommand.ParseInvocation(tc.command)
			require.NoError(t, err)
			_, err = forkclicommand.ParseCall(schema, invocation)
			requireCode(t, err, forkclitool.ErrorUsage)
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, err.Error(), "secret")
		})
	}
}

func TestParseCallRejects(t *testing.T) {
	t.Parallel()
	schema := json.RawMessage(restrictedSchema)

	for _, tc := range []struct {
		name    string
		command string
		code    forkclitool.ErrorCode
		want    string
	}{
		{"MalformedJSON", `coder tool make --json '{"name":'`, forkclitool.ErrorUsage, "must hold a JSON object"},
		{"NotAnObject", `coder tool make --json '["dev"]'`, forkclitool.ErrorUsage, "must hold a JSON object"},
		{"TrailingJSON", `coder tool make --json '{} {}'`, forkclitool.ErrorUsage, "data after the JSON object"},
		{"EmptyJSON", `coder tool make --json ''`, forkclitool.ErrorUsage, "is empty"},
		{"RepeatedJSON", `coder tool make --json '{}' --json '{}'`, forkclitool.ErrorUsage, "more than once"},
		{"UnknownFlag", "coder tool make --nope", forkclitool.ErrorUsage, "unknown flag --nope"},
		{"Positional", "coder tool make dev", forkclitool.ErrorUsage, "unexpected argument"},
		{"MissingValue", "coder tool make --name", forkclitool.ErrorUsage, "needs a value"},
		{"BadInteger", "coder tool make --count three", forkclitool.ErrorUsage, "must be an integer"},
		{"JSONOnlyField", `coder tool make --two\ words x`, forkclitool.ErrorUsage, "set only through --json"},
		{
			// The inline source is bounded like an unnegotiated CLI input.
			"InlineTooLarge",
			`coder tool make --json '{"name":"` + strings.Repeat("a", forkclitool.MaxHelloBytes) + `"}'`,
			forkclitool.ErrorTooLarge, "larger than",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			invocation, err := forkclicommand.ParseInvocation(tc.command)
			require.NoError(t, err)
			_, callErr := forkclicommand.ParseCall(schema, invocation)
			requireCode(t, callErr, tc.code)
			require.ErrorContains(t, callErr, tc.want)

			args, err := forkclicommand.Parse(tc.command)
			require.NoError(t, err)
			cliInvocation, err := forktoolcli.ParseInvocation(args)
			require.NoError(t, err)
			_, cliErr := forktoolcli.ParseCall(schema, cliInvocation.Args, forktoolcli.Inputs{})
			require.EqualError(t, callErr, cliErr.Error())
		})
	}

	t.Run("NotATool", func(t *testing.T) {
		t.Parallel()
		invocation, err := forkclicommand.ParseInvocation("coder tool list")
		require.NoError(t, err)
		_, err = forkclicommand.ParseCall(schema, invocation)
		requireCode(t, err, forkclitool.ErrorInternal)
	})

	t.Run("BadSchema", func(t *testing.T) {
		t.Parallel()
		invocation, err := forkclicommand.ParseInvocation("coder tool make")
		require.NoError(t, err)
		_, err = forkclicommand.ParseCall(json.RawMessage(`{"type":"array"}`), invocation)
		requireCode(t, err, forkclitool.ErrorInternal)
	})
}

// TestParseInvocationRejects checks that compound or malformed commands and
// misplaced flags fail before any schema is needed, without quoting the
// command.
func TestParseInvocationRejects(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		command string
		want    string
	}{
		{"Chained", `coder tool make --json '{"name":"secret"}'; coder tool list`, "second command"},
		{"Piped", `printf secret | coder tool make --json -`, "pipe or command list"},
		{"AndList", `coder tool make --name secret && coder tool list`, "pipe or command list"},
		{"Redirected", `coder tool make --json - < secret.json`, "redirection"},
		{"Substitution", `coder tool make --json "$(cat secret.json)"`, "command substitution"},
		{"Expansion", `coder tool make --name "$SECRET"`, "parameter expansion"},
		{"Background", `coder tool make --name secret &`, "background"},
		{"Assignment", `SECRET=1 coder tool make`, "environment assignment"},
		{"Unterminated", `coder tool make --json '{"name":"secret"}`, "not valid shell syntax"},
		{"Glob", `coder tool make --name secret*`, "unquoted"},
		{"FlagBeforeTool", `coder tool --json '{"name":"secret"}' make`, "must follow a subcommand or a tool name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := forkclicommand.ParseInvocation(tc.command)
			requireCode(t, err, forkclitool.ErrorUsage)
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, err.Error(), "secret")
		})
	}
}
