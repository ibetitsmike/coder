package chatd

// This file is fork code: it lets a descendant chat of the
// fork-nested-subagents experiment use the secret answers the user gave to
// its ask_user_question calls without the model ever seeing them.
// withSecretAnswers wraps the turn's tools.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatd/mcpclient"
	"github.com/coder/coder/v2/codersdk"
)

// secretInputTools get the value in place of its placeholder. Tools that
// pass their input to another model, such as spawn_agent and message_agent,
// keep the placeholder.
var secretInputTools = []string{chattool.ExecuteToolName, chattool.WriteFileToolName, chattool.EditFilesToolName}

// attachFileToolName is the name chattool.AttachFile gives its tool.
const attachFileToolName = "attach_file"

// secretMediaWithheldNote replaces the image, document or attachments of a
// tool result while the chat holds secret answers.
const secretMediaWithheldNote = "The media output and attachments of this tool are withheld while this chat holds secret answers."

// A chat file is linked to the chat, and everyone who may read the chat
// sees its name and can download it, so no file is stored while the chat
// that would get it holds secret answers.
const (
	attachWithheldNote    = "Not attached: this chat holds secret answers, so attach_file stores nothing. You may give the user the workspace path instead."
	recordingWithheldNote = "The desktop recording of this agent was not stored, because this chat holds secret answers."
)

// secretFileGuard marks the context of a tool call while the chat holds
// secret answers, so a file store deeper in the call stores nothing.
type secretFileGuard struct {
	recordingWithheld bool
}

type secretFileGuardKey struct{}

// forkSecretRecordingWithheld reports whether the chat that runs the call
// of ctx holds secret answers, so its desktop recording is not stored.
func forkSecretRecordingWithheld(ctx context.Context) bool {
	guard, ok := ctx.Value(secretFileGuardKey{}).(*secretFileGuard)
	if !ok {
		return false
	}
	guard.recordingWithheld = true
	return true
}

// secretPlaceholder is the text the model writes where a secret answer
// belongs, and the text that replaces the value in tool output.
func secretPlaceholder(toolCallID string) string {
	return "{{secret:" + toolCallID + "}}"
}

// withSecretAnswers wraps every tool of a chat that asks descendant
// questions and holds secret answers, so the tool input gets the answers
// and no tool output returns them to the model. An answer arrives as the
// user message that starts a turn, so the answers read here hold for the
// whole turn.
func (p *Server) withSecretAnswers(ctx context.Context, tools []fantasy.AgentTool, chat database.Chat) []fantasy.AgentTool {
	if !p.descendantQuestionsEnabled(chat) {
		return tools
	}
	answers, err := p.secretAnswers(ctx, chat.ID)
	if err != nil {
		// Each call then reads the answers itself and fails if it cannot,
		// so no value reaches the model unscrubbed.
		p.logger.Warn(ctx, "read secret answers for turn", slog.F("chat_id", chat.ID), slog.Error(err))
	} else if len(answers) == 0 {
		return tools
	}
	for i, tool := range tools {
		wrapped := secretAnswerTool{
			AgentTool:   tool,
			server:      p,
			chatID:      chat.ID,
			answers:     answers,
			readPerCall: err != nil,
			substitute:  slices.Contains(secretInputTools, tool.Info().Name),
		}
		// Turn setup reads the MCP server of a tool through this interface.
		if mcp, ok := tool.(mcpclient.MCPToolIdentifier); ok {
			wrapped.mcp = true
			tools[i] = secretAnswerMCPTool{secretAnswerTool: wrapped, mcp: mcp}
			continue
		}
		tools[i] = wrapped
	}
	return tools
}

type secretAnswerTool struct {
	fantasy.AgentTool
	server      *Server
	chatID      uuid.UUID
	answers     []forkdb.ChatSecretAnswer
	readPerCall bool
	substitute  bool
	// mcp marks the tool of an MCP server, which the script route of bash
	// never gives a value, whatever its name.
	mcp bool
}

// The chat loop finds these optional methods by type assertion, so the
// wrapper forwards them and returns what an unimplemented one means.

func (t secretAnswerTool) SerialToolCalls() bool {
	serial, ok := t.AgentTool.(interface{ SerialToolCalls() bool })
	return ok && serial.SerialToolCalls()
}

func (t secretAnswerTool) ToolCallOrderKey(input string) string {
	ordered, ok := t.AgentTool.(interface{ ToolCallOrderKey(string) string })
	if !ok {
		return ""
	}
	return ordered.ToolCallOrderKey(input)
}

func (t secretAnswerTool) HaltedToolCallError() (string, bool) {
	halting, ok := t.AgentTool.(interface{ HaltedToolCallError() (string, bool) })
	if !ok {
		return "", false
	}
	return halting.HaltedToolCallError()
}

func (t secretAnswerTool) ObserveStepToolCalls(names []string) {
	if observer, ok := t.AgentTool.(interface{ ObserveStepToolCalls([]string) }); ok {
		observer.ObserveStepToolCalls(names)
	}
}

func (t secretAnswerTool) ObserveStepToolResults(names []string, errored []bool) {
	if observer, ok := t.AgentTool.(interface{ ObserveStepToolResults([]string, []bool) }); ok {
		observer.ObserveStepToolResults(names, errored)
	}
}

// The token budget finds the turn's fallback on its new_context tool.
func (t secretAnswerTool) tokenBudgetFallback() (codersdk.ForkTokenBudgetFallback, bool) {
	snapshot, ok := t.AgentTool.(tokenBudgetFallbackTool)
	if !ok {
		return "", false
	}
	return snapshot.tokenBudgetFallback()
}

type secretAnswerMCPTool struct {
	secretAnswerTool
	mcp mcpclient.MCPToolIdentifier
}

func (t secretAnswerMCPTool) MCPServerConfigID() uuid.UUID {
	return t.mcp.MCPServerConfigID()
}

func (t secretAnswerTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	answers := t.answers
	// A nested call of a script uses the answers of its bash call, which
	// the bridge checked its input against.
	route := secretScriptRouteFrom(ctx)
	if route != nil {
		answers = route.answers
	} else if t.readPerCall {
		var err error
		answers, err = t.server.secretAnswers(ctx, t.chatID)
		if err != nil {
			t.server.logger.Error(ctx, "read secret answers", slog.F("chat_id", t.chatID), slog.Error(err))
			return fantasy.NewTextErrorResponse("failed to read the secret answers of this chat; try again"), nil
		}
	}
	if len(answers) == 0 {
		return t.AgentTool.Run(ctx, call)
	}
	if t.Info().Name == attachFileToolName {
		return fantasy.NewTextErrorResponse(attachWithheldNote), nil
	}
	guard := &secretFileGuard{}
	ctx = context.WithValue(ctx, secretFileGuardKey{}, guard)
	switch {
	case route != nil:
		// Only write_file and edit_files get a value on the script route.
		// Every other tool, execute included, gets the placeholder.
		if t.substitute && !t.mcp && t.Info().Name != chattool.ExecuteToolName {
			input, err := substituteSecretAnswersJSON(call.Input, answers)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			call.Input = input
		}
	case t.Info().Name == chattool.ExecuteToolName:
		input, err := substituteExecuteSecretAnswers(call.Input, answers)
		if err != nil {
			return fantasy.NewTextErrorResponse(err.Error()), nil
		}
		call.Input = input
	case t.substitute:
		call.Input = substituteSecretAnswers(call.Input, answers)
	}
	resp, err := t.runScrubbingPanic(ctx, call, answers)
	forkCLIMediaWithhold(ctx, func(s string) string { return scrubSecretAnswers(s, answers) })
	resp.Content = scrubSecretAnswers(resp.Content, answers)
	resp.Metadata = scrubSecretAnswers(resp.Metadata, answers)
	// An image, a document or an attached file can show a value that no
	// scrub finds. The prompt of the next step resolves attachments to
	// their bytes.
	withheld := len(resp.Data) > 0
	if withheld {
		resp.Data = nil
		resp.Type = "text"
		resp.MediaType = ""
	}
	if attachments, _ := chattool.AttachmentsFromMetadata(resp.Metadata); len(attachments) > 0 {
		resp.Metadata = ""
		withheld = true
	}
	if withheld {
		resp.Content = strings.TrimSpace(resp.Content + "\n" + secretMediaWithheldNote)
	}
	if guard.recordingWithheld {
		resp.Content = withRecordingWithheldNote(resp.Content)
	}
	if err != nil {
		if scrubbed := scrubSecretAnswers(err.Error(), answers); scrubbed != err.Error() {
			err = errors.New(scrubbed)
		}
	}
	return resp, err
}

// withRecordingWithheldNote adds the note to the JSON object of a
// wait_agent result, or after any other content.
func withRecordingWithheldNote(content string) string {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(content), &fields); err != nil || fields == nil {
		return strings.TrimSpace(content + "\n" + recordingWithheldNote)
	}
	note, err := json.Marshal(recordingWithheldNote)
	if err != nil {
		return strings.TrimSpace(content + "\n" + recordingWithheldNote)
	}
	fields["recording_withheld"] = note
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(fields); err != nil {
		return strings.TrimSpace(content + "\n" + recordingWithheldNote)
	}
	return strings.TrimSpace(out.String())
}

// runScrubbingPanic runs the wrapped tool. A panic goes on with its text
// scrubbed, because the chat loop recovers it and returns its text as the
// tool result. http.ErrAbortHandler goes on as is, and runtime.Goexit
// recovers nothing, so it goes on too.
func (t secretAnswerTool) runScrubbingPanic(ctx context.Context, call fantasy.ToolCall, answers []forkdb.ChatSecretAnswer) (fantasy.ToolResponse, error) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		//nolint:errorlint // Only the bare sentinel passes as is. A wrapped error has text and is scrubbed.
		if r == http.ErrAbortHandler {
			panic(r)
		}
		text := fmt.Sprint(r)
		if scrubbed := scrubSecretAnswers(text, answers); scrubbed != text {
			panic(scrubbed)
		}
		panic(r)
	}()
	return t.AgentTool.Run(ctx, call)
}

func (p *Server) secretAnswers(ctx context.Context, chatID uuid.UUID) ([]forkdb.ChatSecretAnswer, error) {
	fdb, err := forkdb.From(p.db)
	if err != nil {
		return nil, err
	}
	return fdb.GetChatSecretAnswersByChatID(ctx, chatID)
}

// ForkSecretAnswerScrubber returns the function that reads the secret
// answers of a chat from db and returns the scrub of them, for output that
// reaches the chat outside its tools, such as the process events that
// workspace agents report. A chat without answers gets text as it is.
func ForkSecretAnswerScrubber(db database.Store) func(ctx context.Context, chatID uuid.UUID) (func(string) string, error) {
	return func(ctx context.Context, chatID uuid.UUID) (func(string) string, error) {
		fdb, err := forkdb.From(db)
		if err != nil {
			return nil, err
		}
		answers, err := fdb.GetChatSecretAnswersByChatID(ctx, chatID)
		if err != nil {
			return nil, err
		}
		if len(answers) == 0 {
			return func(text string) string { return text }, nil
		}
		return func(text string) string { return scrubSecretAnswers(text, answers) }, nil
	}
}

// substituteSecretAnswers replaces each placeholder in input, a JSON
// object, with its value escaped for a JSON string, so the input stays
// valid JSON.
func substituteSecretAnswers(input string, answers []forkdb.ChatSecretAnswer) string {
	for _, answer := range answers {
		input = strings.ReplaceAll(input, secretPlaceholder(answer.ToolCallID), jsonStringContent(answer.Value))
	}
	return input
}

// substituteExecuteSecretAnswers rewrites the command of an execute input
// so the shell never parses a value as code: the command starts with a
// shell-quoted assignment of each value it uses, and each placeholder
// becomes an expansion of that variable. Placeholders in the other
// parameters, such as workdir, get the value as substituteSecretAnswers
// writes it.
func substituteExecuteSecretAnswers(input string, answers []forkdb.ChatSecretAnswer) (string, error) {
	var args map[string]any
	if err := json.Unmarshal([]byte(input), &args); err != nil {
		return input, nil
	}
	command, ok := args["command"].(string)
	if !ok {
		return input, nil
	}
	var assignments strings.Builder
	var vars []secretShellVariable
	for i, answer := range answers {
		placeholder := secretPlaceholder(answer.ToolCallID)
		if !strings.Contains(command, placeholder) {
			continue
		}
		if secretArithmeticUnsafe(answer.Value) {
			return "", xerrors.Errorf("the value of %s holds [ and then $ or a backtick, which Bash runs as code where it evaluates a variable as arithmetic, so execute does not take it; "+
				"write it to a file with write_file and read it from there", placeholder)
		}
		name := secretShellVariableName(command, i+1)
		vars = append(vars, secretShellVariable{placeholder: placeholder, name: name})
		_, _ = fmt.Fprintf(&assignments, "%s=%s; ", name, shellQuote(answer.Value))
	}
	if len(vars) == 0 {
		return substituteSecretAnswers(input, answers), nil
	}
	// The other parameters get their values before the command gets the
	// assignments, because a value can hold a placeholder.
	rest := maps.Clone(args)
	delete(rest, "command")
	data, err := json.Marshal(rest)
	if err != nil {
		return "", xerrors.Errorf("encode the execute input: %w", err)
	}
	if err := json.Unmarshal([]byte(substituteSecretAnswers(string(data), answers)), &args); err != nil {
		return "", xerrors.Errorf("decode the execute input: %w", err)
	}
	args["command"] = assignments.String() + expandSecretShellVariables(command, vars)
	data, err = json.Marshal(args)
	if err != nil {
		return "", xerrors.Errorf("encode the execute input: %w", err)
	}
	return string(data), nil
}

// secretArithmeticUnsafe reports whether Bash can run part of value as code
// when it evaluates a variable that holds value as arithmetic, for example
// in $(( )), (( )), let or [[ -eq ]]. Such an evaluation expands only the
// subscripts of array references in value, so a value is safe unless a $
// or a backtick follows a [. Other places where Bash evaluates a variable
// again, such as an associative array subscript or indirect expansion, are
// ones the command picks, outside the accidental exposure the scrub covers.
func secretArithmeticUnsafe(value string) bool {
	i := strings.IndexByte(value, '[')
	return i >= 0 && strings.ContainsAny(value[i:], "$`")
}

// secretShellVariableName returns the variable for the nth answer, with
// underscores added until command does not hold the name, so the command
// cannot assign or unset it.
func secretShellVariableName(command string, n int) string {
	name := fmt.Sprintf("CODER_SECRET_ANSWER_%d", n)
	for strings.Contains(command, name) {
		name += "_"
	}
	return name
}

type secretShellVariable struct {
	placeholder string
	name        string
}

// expandSecretShellVariables replaces each placeholder in command with an
// expansion of its variable that keeps the value one word in the quotes
// around it. The quote scan skips backslash escapes but not command
// substitutions or here-documents. A wrong guess there only splits the
// value or keeps the expansion as text; the shell never runs the value.
func expandSecretShellVariables(command string, vars []secretShellVariable) string {
	var out strings.Builder
	var quote byte
	for i := 0; i < len(command); {
		if v, ok := matchSecretShellVariable(command[i:], vars); ok {
			switch quote {
			case '"':
				out.WriteString("${" + v.name + "}")
			case '\'':
				out.WriteString(`'"${` + v.name + `}"'`)
			default:
				out.WriteString(`"${` + v.name + `}"`)
			}
			i += len(v.placeholder)
			continue
		}
		c := command[i]
		switch {
		case c == '\\' && quote != '\'' && i+1 < len(command):
			out.WriteString(command[i : i+2])
			i += 2
			continue
		case c == quote:
			quote = 0
		case quote == 0 && (c == '\'' || c == '"'):
			quote = c
		}
		out.WriteByte(c)
		i++
	}
	return out.String()
}

func matchSecretShellVariable(text string, vars []secretShellVariable) (secretShellVariable, bool) {
	for _, v := range vars {
		if strings.HasPrefix(text, v.placeholder) {
			return v, true
		}
	}
	return secretShellVariable{}, false
}

// bashANSICContent returns value as Bash writes it between $' and ' when
// it quotes a word with a control character, as set -x and ${v@Q} do. Bash
// keeps a printable UTF-8 character in a UTF-8 locale and writes each
// non-ASCII byte in octal in the C locale; octalNonASCII picks the latter.
func bashANSICContent(value string, octalNonASCII bool) string {
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch c {
		case 0x1b:
			out.WriteString(`\E`)
		case '\a':
			out.WriteString(`\a`)
		case '\b':
			out.WriteString(`\b`)
		case '\f':
			out.WriteString(`\f`)
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		case '\v':
			out.WriteString(`\v`)
		case '\\', '\'':
			out.WriteByte('\\')
			out.WriteByte(c)
		default:
			if c < 0x20 || c == 0x7f || (c >= 0x80 && octalNonASCII) {
				_, _ = fmt.Fprintf(&out, `\%03o`, c)
				continue
			}
			out.WriteByte(c)
		}
	}
	return out.String()
}

// shellQuote returns value as one single-quoted POSIX shell word.
func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// bashBackslashQuote returns value as Bash's printf %q writes a word with no
// control character: each character that the shell would expand or split
// on, with a backslash before it. Bash 3 leaves each ~ as is, and later
// versions escape a ~ that starts a word or follows = or :, which
// escapeTilde selects.
func bashBackslashQuote(value string, escapeTilde bool) string {
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		c := value[i]
		if strings.IndexByte(" \t\n'\"\\|&;()<>!{}*[?]^$`,", c) >= 0 ||
			(c == '~' && escapeTilde && (i == 0 || value[i-1] == '=' || value[i-1] == ':')) ||
			(c == '#' && i == 0) {
			out.WriteByte('\\')
		}
		out.WriteByte(c)
	}
	return out.String()
}

// bashDoubleQuoteContent returns value as Bash's declare -p writes it in
// "...": with a backslash before each ", $, ` and \.
func bashDoubleQuoteContent(value string) string {
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		if strings.IndexByte("\"$`\\", value[i]) >= 0 {
			out.WriteByte('\\')
		}
		out.WriteByte(value[i])
	}
	return out.String()
}

// secretFragmentMinBytes is the shortest prefix or suffix of a value that
// scrubSecretAnswers replaces. Tools that cap their output can cut a value,
// so the whole value no longer matches.
const secretFragmentMinBytes = 8

// scrubSecretAnswers replaces each value in text with its placeholder: as
// is, shell-quoted, and as escaped in a JSON string, then each remaining
// prefix or suffix of a form of at least secretFragmentMinBytes. A value,
// or such a part of it, that shows only after some layers of JSON string
// escapes are decoded is replaced too. Longer values go first, so a value
// that contains another one is replaced whole.
func scrubSecretAnswers(text string, answers []forkdb.ChatSecretAnswer) string {
	if text == "" {
		return text
	}
	answers = slices.Clone(answers)
	slices.SortFunc(answers, func(a, b forkdb.ChatSecretAnswer) int {
		return len(b.Value) - len(a.Value)
	})
	forms := make([][][]byte, len(answers))
	values := make([][][]byte, len(answers))
	for i, answer := range answers {
		if answer.Value == "" {
			continue
		}
		for _, form := range secretAnswerForms(answer.Value) {
			forms[i] = append(forms[i], []byte(form))
		}
		values[i] = [][]byte{[]byte(answer.Value)}
	}
	source := []byte(text)
	spans := findSecretSpans(source, forms)
	if bytes.IndexByte(source, '\\') >= 0 {
		spans = addNestedSecretSpans(source, spans, values)
	}
	return replaceSecretSpans(text, spans, answers)
}

// secretAnswerForms returns value as is, shell-quoted, as Bash's printf %q
// escapes it with backslashes, as Bash writes it in "..." and in $'...', each
// also as Go's %q and %+q write it in a string, and as JSON
// encoders escape it in a string: with or without HTML escapes, with
// non-ASCII characters as is or escaped, with lowercase or uppercase hex in
// escapes, and with / as is and escaped.
func secretAnswerForms(value string) []string {
	var forms []string
	for _, v := range []string{
		value, shellQuote(value), bashBackslashQuote(value, false), bashBackslashQuote(value, true),
		bashDoubleQuoteContent(value),
		bashANSICContent(value, false), bashANSICContent(value, true),
	} {
		quoted, quotedASCII := strconv.Quote(v), strconv.QuoteToASCII(v)
		forms = append(forms, v, quoted[1:len(quoted)-1], quotedASCII[1:len(quotedASCII)-1])
		for _, content := range []string{jsonStringContent(v), jsonStringContentNoHTMLEscape(v)} {
			upper := upperJSONEscapes(content)
			for _, form := range []string{
				content, upper,
				jsonStringContentASCII(content, "\\u%04x"), jsonStringContentASCII(upper, "\\u%04X"),
			} {
				forms = append(forms, form, strings.ReplaceAll(form, "/", `\/`))
			}
		}
	}
	return forms
}

// upperJSONEscapes returns JSON string content with the hex digits of each
// \u escape in uppercase.
func upperJSONEscapes(content string) string {
	b := []byte(content)
	for i := 0; i < len(b)-1; i++ {
		if b[i] != '\\' {
			continue
		}
		i++
		if b[i] != 'u' {
			continue
		}
		for j := i + 1; j < len(b) && j <= i+4; j++ {
			if b[j] >= 'a' && b[j] <= 'f' {
				b[j] -= 'a' - 'A'
			}
		}
		i += 4
	}
	return string(b)
}

// jsonStringContent returns value as json.Marshal writes it inside a JSON
// string.
func jsonStringContent(value string) string {
	data, err := json.Marshal(value)
	if err != nil {
		return value
	}
	return string(data[1 : len(data)-1])
}

// jsonStringContentASCII rewrites JSON string content for an encoder that
// writes every non-ASCII character as a \u escape in format, such as
// Python's default json.dumps. A character outside the Basic Multilingual
// Plane becomes a UTF-16 surrogate pair.
func jsonStringContentASCII(content, format string) string {
	var out strings.Builder
	for _, r := range content {
		if r < 0x7f {
			out.WriteRune(r)
			continue
		}
		if r1, r2 := utf16.EncodeRune(r); r1 != unicode.ReplacementChar {
			_, _ = fmt.Fprintf(&out, format+format, r1, r2)
			continue
		}
		_, _ = fmt.Fprintf(&out, format, r)
	}
	return out.String()
}

// jsonStringContentNoHTMLEscape is jsonStringContent for an encoder that
// leaves <, > and & as they are.
func jsonStringContentNoHTMLEscape(value string) string {
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return value
	}
	data := strings.TrimSuffix(buf.String(), "\n")
	return data[1 : len(data)-1]
}
