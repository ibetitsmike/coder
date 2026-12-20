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
			"HelpTopic", "coder tool help create_workspace",
			[]string{"help", "create_workspace"},
			forktoolcli.Invocation{Kind: forktoolcli.KindTool, Tool: "create_workspace", Args: []string{"--help"}},
		},
		{
			"List", `coder tool list --output 'json'`,
			[]string{"list", "--output", "json"},
			forktoolcli.Invocation{Kind: forktoolcli.KindList, Args: []string{"--output", "json"}},
		},
		{
			"Whoami", "coder tool whoami --output=text",
			[]string{"whoami", "--output=text"},
			forktoolcli.Invocation{Kind: forktoolcli.KindWhoami, Args: []string{"--output=text"}},
		},
		{
			"Tool", `coder tool "create_workspace" --name dev`,
			[]string{"create_workspace", "--name", "dev"},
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

			switch got.Kind {
			case forktoolcli.KindHelp:
				// The CLI shows help for any help invocation and ignores its flags.
				options, err := forkclicommand.ParseOptions(got)
				require.NoError(t, err)
				require.True(t, options.Help)
			case forktoolcli.KindList, forktoolcli.KindWhoami:
				options, err := forkclicommand.ParseOptions(got)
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
		options, err := forkclicommand.ParseOptions(invocation)
		require.NoError(t, err)
		require.Equal(t, forktoolcli.OutputJSON, options.Output)
	})

	t.Run("OptionsHelp", func(t *testing.T) {
		t.Parallel()
		invocation, err := forkclicommand.ParseInvocation("coder tool whoami --help --nope")
		require.NoError(t, err)
		options, err := forkclicommand.ParseOptions(invocation)
		require.NoError(t, err)
		require.True(t, options.Help)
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
			[]string{"make", "--json", "-", "-h"},
			"", true,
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
	}{
		{"Stdin", "coder tool make --json -"},
		{"StdinEquals", "coder tool make --json=-"},
		{"StdinWithFlags", "coder tool make --name dev --json -"},
		{"File", "coder tool make --json @secret-input.json"},
		{"FileEquals", "coder tool make --json=@/etc/secret-path"},
		{"QuotedFile", `coder tool make --json '@/etc/secret-path'`},
		{"BareAt", "coder tool make --json @"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			invocation, err := forkclicommand.ParseInvocation(tc.command)
			require.NoError(t, err)
			_, err = forkclicommand.ParseCall(schema, invocation)
			requireCode(t, err, forkclitool.ErrorUsage)
			require.ErrorContains(t, err, "--json - and --json @file are not available here")
			require.NotContains(t, err.Error(), "secret")
		})
	}
}

// TestParseCallRejects checks that a bad tool command fails with the same
// error code as the CLI, and with fixed guidance instead of its message.
func TestParseCallRejects(t *testing.T) {
	t.Parallel()
	schema := json.RawMessage(restrictedSchema)

	for _, tc := range []struct {
		name    string
		command string
		code    forkclitool.ErrorCode
		want    string
	}{
		{"MalformedJSON", `coder tool make --json '{"name":'`, forkclitool.ErrorUsage, "one inline --json object"},
		{"NotAnObject", `coder tool make --json '["dev"]'`, forkclitool.ErrorUsage, "one inline --json object"},
		{"TrailingJSON", `coder tool make --json '{} {}'`, forkclitool.ErrorUsage, "one inline --json object"},
		{"EmptyJSON", `coder tool make --json ''`, forkclitool.ErrorUsage, "one inline --json object"},
		{"RepeatedJSON", `coder tool make --json '{}' --json '{}'`, forkclitool.ErrorUsage, "one inline --json object"},
		{"UnknownFlag", "coder tool make --nope", forkclitool.ErrorUsage, "coder tool <tool> --help"},
		{"Positional", "coder tool make dev", forkclitool.ErrorUsage, "coder tool <tool> --help"},
		{"MissingValue", "coder tool make --name", forkclitool.ErrorUsage, "--<field> flags"},
		{"BadInteger", "coder tool make --count three", forkclitool.ErrorUsage, "--<field> flags"},
		{"JSONOnlyField", `coder tool make --two\ words x`, forkclitool.ErrorUsage, "one inline --json object"},
		{
			// The inline source is bounded like an unnegotiated CLI input.
			"InlineTooLarge",
			`coder tool make --json '{"name":"` + strings.Repeat("a", forkclitool.MaxHelloBytes) + `"}'`,
			forkclitool.ErrorTooLarge, "inline --json input is larger than 65536 bytes",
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
			requireCode(t, cliErr, tc.code)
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
		require.ErrorContains(t, err, "the tool's input schema cannot be turned into flags")
	})
}

// TestParseOptionsRejects checks that bad list and whoami flags fail with the
// CLI's error code and fixed guidance.
func TestParseOptionsRejects(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		command string
	}{
		{"UnknownFlag", "coder tool list --nope"},
		{"BadOutput", "coder tool whoami --output yaml"},
		{"MissingOutput", "coder tool list --output"},
		{"Positional", "coder tool whoami me"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			invocation, err := forkclicommand.ParseInvocation(tc.command)
			require.NoError(t, err)
			_, err = forkclicommand.ParseOptions(invocation)
			requireCode(t, err, forkclitool.ErrorUsage)
			require.ErrorContains(t, err, "list and whoami take only --output text|json and --help")

			args, err := forkclicommand.Parse(tc.command)
			require.NoError(t, err)
			cliInvocation, err := forktoolcli.ParseInvocation(args)
			require.NoError(t, err)
			_, cliErr := forktoolcli.ParseOptions(cliInvocation.Args)
			requireCode(t, cliErr, forkclitool.ErrorUsage)
		})
	}

	t.Run("NotDiscovery", func(t *testing.T) {
		t.Parallel()
		invocation, err := forkclicommand.ParseInvocation("coder tool make --name dev")
		require.NoError(t, err)
		_, err = forkclicommand.ParseOptions(invocation)
		requireCode(t, err, forkclitool.ErrorInternal)
	})
}

// TestParseInvocationRejects checks that compound or malformed commands and
// misplaced flags fail before any schema is needed, without quoting the
// command. Syntax errors keep their position.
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := forkclicommand.ParseInvocation(tc.command)
			requireCode(t, err, forkclitool.ErrorUsage)
			require.ErrorContains(t, err, tc.want)
			require.ErrorContains(t, err, " at 1:")
			require.NotContains(t, err.Error(), "secret")
		})
	}

	t.Run("FlagBeforeTool", func(t *testing.T) {
		t.Parallel()
		command := `coder tool --json '{"name":"secret"}' make`
		_, err := forkclicommand.ParseInvocation(command)
		requireCode(t, err, forkclitool.ErrorUsage)
		require.ErrorContains(t, err, "coder tool list, coder tool whoami or coder tool <tool> [flags]")
		require.NotContains(t, err.Error(), "secret")

		args, err := forkclicommand.Parse(command)
		require.NoError(t, err)
		_, cliErr := forktoolcli.ParseInvocation(args)
		requireCode(t, cliErr, forkclitool.ErrorUsage)
	})
}

// sentinel stands for user arguments and schema contents that an error must
// never echo. The CLI's own error quotes it in each case below, so the check
// proves that the wrapper drops it.
const sentinel = "SENTINEL"

// sentinelSchema is a valid schema with a sentinel in a field that can be set
// only through --json.
const sentinelSchema = `{
	"type": "object",
	"properties": {
		"name":     {"type": "string"},
		"count":    {"type": "integer"},
		"verbose":  {"type": "boolean"},
		"metadata": {"type": "object"},
		"SENTINEL words": {"type": "string"}
	}
}`

func TestRestrictedErrorsOmitArguments(t *testing.T) {
	t.Parallel()

	type stage int
	const (
		invocationStage stage = iota
		optionsStage
		callStage
	)

	for _, tc := range []struct {
		name    string
		stage   stage
		schema  string
		command string
		code    forkclitool.ErrorCode
		// echoes is whether the CLI's own error quotes the sentinel.
		echoes bool
	}{
		{"FirstTokenEquals", invocationStage, "", "coder tool --json=SENTINEL make", forkclitool.ErrorUsage, true},
		{"FirstTokenFlag", invocationStage, "", "coder tool --SENTINEL", forkclitool.ErrorUsage, true},
		{"FirstTokenOutput", invocationStage, "", "coder tool --output=SENTINEL", forkclitool.ErrorUsage, true},
		{"ListOutput", optionsStage, "", "coder tool list --output SENTINEL", forkclitool.ErrorUsage, true},
		{"ListOutputEquals", optionsStage, "", "coder tool list --output=SENTINEL", forkclitool.ErrorUsage, true},
		{"ListFlag", optionsStage, "", "coder tool list --SENTINEL", forkclitool.ErrorUsage, true},
		{"WhoamiPositional", optionsStage, "", "coder tool whoami SENTINEL", forkclitool.ErrorUsage, true},
		{"Positional", callStage, sentinelSchema, "coder tool make SENTINEL", forkclitool.ErrorUsage, true},
		{"UnknownFlag", callStage, sentinelSchema, "coder tool make --SENTINEL", forkclitool.ErrorUsage, true},
		{"UnknownFlagEquals", callStage, sentinelSchema, "coder tool make --SENTINEL=x", forkclitool.ErrorUsage, true},
		{"BadOutput", callStage, sentinelSchema, "coder tool make --output SENTINEL", forkclitool.ErrorUsage, true},
		{"BadInteger", callStage, sentinelSchema, "coder tool make --count SENTINEL", forkclitool.ErrorUsage, true},
		{"BadIntegerEquals", callStage, sentinelSchema, "coder tool make --count=SENTINEL", forkclitool.ErrorUsage, true},
		{"BadBoolean", callStage, sentinelSchema, "coder tool make --verbose=SENTINEL", forkclitool.ErrorUsage, true},
		{"BadObject", callStage, sentinelSchema, "coder tool make --metadata SENTINEL", forkclitool.ErrorUsage, true},
		{"MalformedJSON", callStage, sentinelSchema, `coder tool make --json '{"name":SENTINEL}'`, forkclitool.ErrorUsage, false},
		{"JSONOnlyField", callStage, sentinelSchema, `coder tool make --SENTINEL\ words x`, forkclitool.ErrorUsage, true},
		{"FileSource", callStage, sentinelSchema, "coder tool make --json @SENTINEL", forkclitool.ErrorUsage, false},
		{"BadSchemaType", callStage, `{"type":"SENTINEL"}`, "coder tool make", forkclitool.ErrorInternal, true},
		{"BadSchemaJSON", callStage, `{"type":SENTINEL}`, "coder tool make", forkclitool.ErrorInternal, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args, err := forkclicommand.Parse(tc.command)
			require.NoError(t, err)

			var got, cli error
			invocation, got := forkclicommand.ParseInvocation(tc.command)
			cliInvocation, cli := forktoolcli.ParseInvocation(args)
			switch tc.stage {
			case invocationStage:
			case optionsStage:
				require.NoError(t, got)
				require.NoError(t, cli)
				_, got = forkclicommand.ParseOptions(invocation)
				_, cli = forktoolcli.ParseOptions(cliInvocation.Args)
			case callStage:
				require.NoError(t, got)
				require.NoError(t, cli)
				_, got = forkclicommand.ParseCall(json.RawMessage(tc.schema), invocation)
				_, cli = forktoolcli.ParseCall(json.RawMessage(tc.schema), cliInvocation.Args, forktoolcli.Inputs{})
			}
			requireCode(t, cli, tc.code)
			requireCode(t, got, tc.code)
			require.NotContains(t, strings.ToLower(got.Error()), strings.ToLower(sentinel))
			if tc.echoes {
				require.Contains(t, cli.Error(), sentinel)
			}
		})
	}
}
