package forkclicommand_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/x/chatd/forkclicommand"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

func TestParseAccepts(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		command string
		want    []string
	}{
		{"Bare", "coder tool", []string{}},
		{"Subcommand", "coder tool list", []string{"list"}},
		{"Whitespace", "  coder   tool\twhoami  --output json \n", []string{"whoami", "--output", "json"}},
		{"QuotedCommandName", `'coder' "tool" list`, []string{"list"}},
		{"HelpTopic", "coder tool help create_workspace", []string{"help", "create_workspace"}},
		{"FlagWithValue", "coder tool list --output=json", []string{"list", "--output=json"}},
		{
			"SingleQuotedJSON",
			`coder tool create_workspace --json '{"name":"dev box","note":"a\nb $HOME ~ *"}'`,
			[]string{"create_workspace", "--json", `{"name":"dev box","note":"a\nb $HOME ~ *"}`},
		},
		{
			// Inside double quotes a backslash quotes only $, `, ", \ and a
			// newline, so JSON escapes such as \n reach the tool intact.
			"DoubleQuotedJSON",
			`coder tool x --json "{\"price\":\"\$5\",\"path\":\"a\\\\b\",\"text\":\"one\ntwo\",\"tick\":\"\` + "`" + `\"}"`,
			[]string{"x", "--json", `{"price":"$5","path":"a\\b","text":"one\ntwo","tick":"` + "`" + `"}`},
		},
		{"ConcatenatedParts", `coder tool x --json='{"a":'"1}"`, []string{"x", `--json={"a":1}`}},
		{"EscapedSpace", `coder tool x --name dev\ box`, []string{"x", "--name", "dev box"}},
		{"EscapedSpecial", `coder tool x \* \~ \$ \{\} \' \"`, []string{"x", "*", "~", "$", "{}", "'", `"`}},
		{"LineContinuation", "coder tool list \\\n  --output json", []string{"list", "--output", "json"}},
		{"QuotedNewline", "coder tool x 'one\ntwo' \"three\nfour\"", []string{"x", "one\ntwo", "three\nfour"}},
		{"SingleQuotesKeepBackslash", `coder tool x 'a\b\'`, []string{"x", `a\b\`}},
		{"EmptyArguments", `coder tool x '' ""`, []string{"x", "", ""}},
		{"QuotedSpecials", `coder tool x '~/*.go' "{a,b}" "[x]?"`, []string{"x", "~/*.go", "{a,b}", "[x]?"}},
		{"Unicode", `coder tool x "héllo" wörld`, []string{"x", "héllo", "wörld"}},
		{"HashInsideWord", "coder tool x a#b", []string{"x", "a#b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := forkclicommand.Parse(tc.command)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestParseRejects(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		command string
		want    string
	}{
		{"Empty", "", "empty"},
		{"OnlyWhitespace", " \n\t", "empty"},
		{"NotCoderTool", "echo hi", "must start with coder tool"},
		{"OnlyCoder", "coder", "must start with coder tool"},
		{"OtherCoderCommand", "coder list", "must start with coder tool"},
		{"PathToCoder", "/usr/bin/coder tool list", "must start with coder tool"},
		{"Wrapper", "exec coder tool list", "must start with coder tool"},
		{"Sudo", "sudo coder tool list", "must start with coder tool"},

		{"SecondCommand", "coder tool list; coder tool whoami", "second command"},
		{"SecondLine", "coder tool list\ncoder tool whoami", "second command"},
		{"TrailingSemicolon", "coder tool list;", "separator"},
		{"And", "coder tool list && rm -rf /", "pipe or command list"},
		{"Or", "coder tool list || true", "pipe or command list"},
		{"Pipe", "coder tool list | cat", "pipe or command list"},
		{"PipeStderr", "coder tool list |& cat", "pipe or command list"},
		{"Background", "coder tool list &", "background"},
		{"Negation", "! coder tool list", "negation"},
		{"Subshell", "(coder tool list)", "command group"},
		{"Block", "{ coder tool list; }", "command group"},
		{"If", "if true; then coder tool list; fi", "compound command"},
		{"Time", "time coder tool list", "time"},
		{"Declaration", "export A=1", "declaration"},
		{"Function", "f() { coder tool list; }", "function definition"},

		{"RedirectOut", "coder tool list > out", "redirection"},
		{"RedirectBoth", "coder tool list &> out", "redirection"},
		{"RedirectDup", "coder tool list 2>&1", "redirection"},
		{"RedirectIn", "coder tool x --json - < input.json", "redirection"},
		{"HereDoc", "coder tool x --json - <<EOF\n{}\nEOF", "redirection"},
		{"HereString", "coder tool x --json - <<< '{}'", "redirection"},
		{"EnvAssignment", "FOO=1 coder tool list", "environment assignment"},
		{"OnlyAssignment", "FOO=1", "environment assignment"},

		{"Parameter", "coder tool x --json $INPUT", "parameter expansion"},
		{"BracedParameter", "coder tool x ${INPUT}", "parameter expansion"},
		{"QuotedParameter", `coder tool x --json "{\"a\":\"$INPUT\"}"`, "parameter expansion"},
		{"CommandSubstitution", "coder tool x $(cat /etc/passwd)", "command substitution"},
		{"Backticks", "coder tool x `id`", "command substitution"},
		{"QuotedBackticks", "coder tool x \"`id`\"", "command substitution"},
		{"Arithmetic", "coder tool x $((1+2))", "arithmetic expansion"},
		{"ProcessSubstitution", "coder tool x --json <(cat input.json)", "process substitution"},
		{"ExtGlob", "coder tool x @(a|b)", "glob pattern"},
		{"Glob", "coder tool x *.go", "'*'"},
		{"GlobQuestion", "coder tool x file?", "'?'"},
		{"GlobClass", "coder tool x [ab]", "'['"},
		{"Brace", "coder tool x {a,b}", "'{'"},
		{"UnquotedJSON", `coder tool x --json {"a":1}`, "'{'"},
		{"Tilde", "coder tool x ~/file", "'~'"},
		{"TildeUser", "coder tool x --path=~root", "'~'"},
		{"LoneDollar", "coder tool x $", "'$'"},
		{"QuotedLoneDollar", `coder tool x "a$"`, "'$'"},
		{"ANSIQuote", `coder tool x $'a\nb'`, "$'' quoting"},
		{"LocaleQuote", `coder tool x $"a"`, `$"" quoting`},

		{"Comment", "coder tool list # note", "comment"},
		{"LeadingComment", "# note\ncoder tool list", "comment"},
		{"UnterminatedSingle", "coder tool x 'abc", "not valid shell syntax"},
		{"UnterminatedDouble", `coder tool x "abc`, "not valid shell syntax"},
		{"UnterminatedSubstitution", "coder tool x $(abc", "not valid shell syntax"},
		{"StrayParen", "coder tool x )", "not valid shell syntax"},
		{"TrailingBackslash", `coder tool x \`, "trailing backslash"},
		{"NUL", "coder tool x a\x00b", "NUL"},
		{"InvalidUTF8", "coder tool x \xff", "UTF-8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := forkclicommand.Parse(tc.command)
			require.Nil(t, got)
			requireCode(t, err, forkclitool.ErrorUsage)
			require.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestParseBounds(t *testing.T) {
	t.Parallel()

	t.Run("MaxArgs", func(t *testing.T) {
		t.Parallel()
		command := "coder tool x" + strings.Repeat(" a", forkclicommand.MaxArgs-1)
		got, err := forkclicommand.Parse(command)
		require.NoError(t, err)
		require.Len(t, got, forkclicommand.MaxArgs)

		_, err = forkclicommand.Parse(command + " a")
		requireCode(t, err, forkclitool.ErrorTooLarge)
	})

	t.Run("MaxCommandBytes", func(t *testing.T) {
		t.Parallel()
		prefix := "coder tool x --json '"
		value := strings.Repeat("a", forkclicommand.MaxCommandBytes-len(prefix)-1)
		got, err := forkclicommand.Parse(prefix + value + "'")
		require.NoError(t, err)
		require.Equal(t, []string{"x", "--json", value}, got)

		_, err = forkclicommand.Parse(prefix + value + "a'")
		requireCode(t, err, forkclitool.ErrorTooLarge)
	})

	t.Run("DeepNesting", func(t *testing.T) {
		t.Parallel()
		prefix := "coder tool x "
		command := prefix + strings.Repeat("$(", (forkclicommand.MaxCommandBytes-len(prefix))/2)
		_, err := forkclicommand.Parse(command)
		requireCode(t, err, forkclitool.ErrorUsage)
	})
}

// TestParseErrorsOmitCommand checks that a rejected command, which can
// carry a tool's JSON input, never appears in the error.
func TestParseErrorsOmitCommand(t *testing.T) {
	t.Parallel()

	const secret = "s3cr3t-value"
	for _, command := range []string{
		`coder tool x --json '{"token":"` + secret + `"}' | cat`,
		`coder tool x --json '{"token":"` + secret + `"}`,
		`coder tool x --json "{\"token\":\"` + secret + `\"}$X"`,
		`coder tool x --json {"token":"` + secret + `"}`,
		`coder tool x ` + secret + `*`,
		secret + `=1 coder tool x`,
		secret + ` tool x`,
		`coder tool x $(` + secret + `)`,
		// The parser's own message would quote the delimiter.
		`coder tool x <<` + secret,
		`coder tool x '` + secret + `' # ` + secret,
	} {
		_, err := forkclicommand.Parse(command)
		require.Error(t, err)
		require.NotContains(t, err.Error(), secret)
	}
}

func TestCalledTools(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		command string
		want    []string
	}{
		{"Sole", "coder tool read_file --path a", []string{"read_file"}},
		{"Quoted", `'coder' "tool" read_file`, []string{"read_file"}},
		{"Pipeline", "coder tool a | coder tool b", []string{"a", "b"}},
		{"Background", "coder tool a &", []string{"a"}},
		{"Assignment", "X=1 coder tool a", []string{"a"}},
		{"Subshell", "(cd x && coder tool a)", []string{"a"}},
		{"Substitution", "echo $(coder tool a)", []string{"a"}},
		{"Function", "f() { coder tool a; }; f", []string{"a"}},
		{"Condition", "if true; then coder tool a; fi", []string{"a"}},
		{"Discovery", "coder tool list", []string{"list"}},
		{"ExpandedName", "coder tool $T", nil},
		{"ExpandedCommand", "$C tool a", nil},
		{"OtherProgram", "exec coder tool a", nil},
		{"TooShort", "coder tool", nil},
		{"Unparseable", "coder tool a (", nil},
		// Parse refuses an oversized command, so it is not parsed here either.
		{"TooLarge", "coder tool a --x " + strings.Repeat("a", forkclicommand.MaxCommandBytes), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, forkclicommand.CalledTools(tc.command))
		})
	}
}

func requireCode(t *testing.T, err error, code forkclitool.ErrorCode) {
	t.Helper()
	cliErr, ok := errors.AsType[*forkclitool.Error](err)
	require.True(t, ok, "error %v is %T, want *forkclitool.Error", err, err)
	require.Equal(t, code, cliErr.Code)
}
