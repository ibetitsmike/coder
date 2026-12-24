package chatd

// This file is fork code: it carries the secret answers of a chat onto the
// script route of bash (#814). A script bash call reads one answer set, and
// every nested call of its script uses that set: the bridge checks the
// call's input against it, the wrapper of the tool substitutes and scrubs
// with it, and the journal stores the input the check returned.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"

	"charm.land/fantasy"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// secretClearMinBytes is the shortest value the bridge looks for in the
// input of a script's call. A shorter value matches too much ordinary text,
// so it is not checked: it is stored as clear text in the journal and
// reaches the hook payloads as clear text.
const secretClearMinBytes = 8

// forkCLISecretInputToolIDs are the script tools that take a secret answer.
// The bridge turns a clear value in their input into its placeholder, and
// their wrapper turns the placeholder back into the value. Every other tool
// is refused a clear value and gets placeholder text as it is.
var forkCLISecretInputToolIDs = map[string]bool{
	string(forkCLISourceBuiltin) + ":" + chattool.WriteFileToolName: true,
	string(forkCLISourceBuiltin) + ":" + chattool.EditFilesToolName: true,
}

var (
	errForkCLISecretNotTaken   = xerrors.New("this tool cannot take a secret answer")
	errForkCLISecretStringOnly = xerrors.New("a secret answer can only go in a string value")
	errForkCLISecretForm       = xerrors.New("this input holds a secret answer in an escaped form; write its placeholder where the value belongs")
	errSecretPlaceholderKey    = xerrors.New("a secret placeholder can only go in a string value")
)

type secretScriptRouteKey struct{}

// secretScriptRoute is the answer set of one script bash call. The bash
// call reads it once, so a new answer during the call changes nothing the
// call does.
type secretScriptRoute struct {
	answers []forkdb.ChatSecretAnswer
}

// withSecretScriptRoute returns ctx for the nested calls of a script bash
// call. A nil route marks a context off the script route.
func withSecretScriptRoute(ctx context.Context, route *secretScriptRoute) context.Context {
	return context.WithValue(ctx, secretScriptRouteKey{}, route)
}

func secretScriptRouteFrom(ctx context.Context) *secretScriptRoute {
	route, _ := ctx.Value(secretScriptRouteKey{}).(*secretScriptRoute)
	return route
}

// forkCLISecretTool returns the secret answer wrapper of the turn's tools,
// and false when the turn does not wrap them.
func forkCLISecretTool(tools []fantasy.AgentTool) (secretAnswerTool, bool) {
	for _, tool := range tools {
		switch wrapped := tool.(type) {
		case secretAnswerTool:
			return wrapped, true
		case secretAnswerMCPTool:
			return wrapped.secretAnswerTool, true
		}
	}
	return secretAnswerTool{}, false
}

// forkCLINameBashInQuestions returns tools with the ask_user_question tool
// marked for a turn that runs commands through bash, so its secret answer
// text names bash. The tools a turn already wrapped keep their wrapper.
func forkCLINameBashInQuestions(tools []fantasy.AgentTool) []fantasy.AgentTool {
	out := slices.Clone(tools)
	for i, tool := range out {
		switch t := tool.(type) {
		case descendantQuestionTool:
			t.bash = true
			out[i] = t
		case secretAnswerTool:
			if q, ok := t.AgentTool.(descendantQuestionTool); ok {
				q.bash = true
				t.AgentTool = q
				out[i] = t
			}
		}
	}
	return out
}

// forkCLISecretCall checks the input of a script's call against the answer
// set of its bash call. It returns the request with the input the call runs
// and binds with, or the result that refuses the call. A context off the
// script route returns req as it is.
func forkCLISecretCall(ctx context.Context, req forkclitool.CallRequest) (forkclitool.CallRequest, *forkclitool.CallResult) {
	route := secretScriptRouteFrom(ctx)
	if route == nil {
		return req, nil
	}
	input, err := forkCLISecretCallInput(req.ToolID, req.Input, route.answers)
	if err != nil {
		return req, &forkclitool.CallResult{
			Version:   forkclitool.Version,
			RequestID: req.RequestID,
			ToolID:    req.ToolID,
			Status:    forkclitool.CallError,
			Error:     forkclitool.NewError(forkclitool.ErrorInvalidInput, err.Error()),
		}
	}
	req.Input = input
	return req, nil
}

// forkCLISecretCallInput looks for each answer of at least
// secretClearMinBytes, in every form the scrub knows, in the decoded input
// of a call of toolID. A value in an object key or a number refuses the
// call. A value in a string refuses it unless the tool takes secret
// answers. Then the value becomes its placeholder, and a form that remains
// refuses the call, and so does a placeholder in an object key of a tool
// that takes answers. The input changes only when a value became a
// placeholder, so the journal binds the call to text that holds no value.
// Input that does not decode, or that is kept as it is, is refused when
// its text holds a value.
func forkCLISecretCallInput(toolID string, input json.RawMessage, answers []forkdb.ChatSecretAnswer) (json.RawMessage, error) {
	forms, pairs := secretClearForms(answers)
	takes := forkCLISecretInputToolIDs[toolID]
	var placeholders []string
	if takes {
		for _, answer := range answers {
			placeholders = append(placeholders, secretPlaceholder(answer.ToolCallID))
		}
	}
	if len(forms) == 0 && len(placeholders) == 0 {
		return input, nil
	}
	holds := func(text string) bool {
		return slices.ContainsFunc(forms, func(form string) bool { return strings.Contains(text, form) })
	}
	value, ok := decodeSecretJSON(string(input))
	if !ok {
		if holds(string(input)) {
			return nil, errForkCLISecretStringOnly
		}
		return input, nil
	}
	replacer := strings.NewReplacer(pairs...)
	changed := false
	out, err := walkSecretJSON(value, func(s string) (string, error) {
		if !holds(s) {
			return s, nil
		}
		if !takes {
			return "", errForkCLISecretNotTaken
		}
		s = replacer.Replace(s)
		if holds(s) {
			return "", errForkCLISecretForm
		}
		changed = true
		return s, nil
	}, func(s string) error {
		if holds(s) {
			return errForkCLISecretStringOnly
		}
		if slices.ContainsFunc(placeholders, func(p string) bool { return strings.Contains(s, p) }) {
			return errSecretPlaceholderKey
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !changed {
		// The walk sees only what decoded, so a value the decoder dropped,
		// such as one under a repeated key, stays in the text.
		if holds(string(input)) {
			return nil, errForkCLISecretStringOnly
		}
		return input, nil
	}
	data, err := encodeSecretJSON(out)
	if err != nil {
		return nil, errForkCLISecretStringOnly
	}
	return json.RawMessage(data), nil
}

// secretClearForms returns every form of the answers the bridge looks for,
// and the replacer pairs that turn each value into its placeholder, longer
// values first, so a value that holds another one is replaced whole.
func secretClearForms(answers []forkdb.ChatSecretAnswer) (forms []string, pairs []string) {
	answers = slices.Clone(answers)
	slices.SortStableFunc(answers, func(a, b forkdb.ChatSecretAnswer) int {
		return len(b.Value) - len(a.Value)
	})
	seen := make(map[string]bool)
	for _, answer := range answers {
		if len(answer.Value) < secretClearMinBytes {
			continue
		}
		pairs = append(pairs, answer.Value, secretPlaceholder(answer.ToolCallID))
		for _, form := range secretAnswerForms(answer.Value) {
			if !seen[form] {
				seen[form] = true
				forms = append(forms, form)
			}
		}
	}
	return forms, pairs
}

// substituteSecretAnswersJSON replaces each placeholder in the string
// values of input with its value, in one pass, so a value that holds a
// placeholder keeps it. A placeholder in an object key fails. Input that
// does not decode, or holds no placeholder, is returned as it is.
func substituteSecretAnswersJSON(input string, answers []forkdb.ChatSecretAnswer) (string, error) {
	value, ok := decodeSecretJSON(input)
	if !ok {
		return input, nil
	}
	answers = slices.Clone(answers)
	slices.SortStableFunc(answers, func(a, b forkdb.ChatSecretAnswer) int {
		return len(b.ToolCallID) - len(a.ToolCallID)
	})
	pairs := make([]string, 0, 2*len(answers))
	for _, answer := range answers {
		pairs = append(pairs, secretPlaceholder(answer.ToolCallID), answer.Value)
	}
	replacer := strings.NewReplacer(pairs...)
	changed := false
	out, err := walkSecretJSON(value, func(s string) (string, error) {
		if replaced := replacer.Replace(s); replaced != s {
			changed = true
			return replaced, nil
		}
		return s, nil
	}, func(s string) error {
		if replacer.Replace(s) != s {
			return errSecretPlaceholderKey
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if !changed {
		return input, nil
	}
	return encodeSecretJSON(out)
}

// walkSecretJSON returns value, as decodeSecretJSON decodes it, with each
// string value replaced by what str returns. other sees each object key
// and the text of each number. An error of either ends the walk.
func walkSecretJSON(value any, str func(string) (string, error), other func(string) error) (any, error) {
	switch v := value.(type) {
	case string:
		return str(v)
	case json.Number:
		return v, other(v.String())
	case []any:
		for i, item := range v {
			out, err := walkSecretJSON(item, str, other)
			if err != nil {
				return nil, err
			}
			v[i] = out
		}
		return v, nil
	case map[string]any:
		for key, item := range v {
			if err := other(key); err != nil {
				return nil, err
			}
			out, err := walkSecretJSON(item, str, other)
			if err != nil {
				return nil, err
			}
			v[key] = out
		}
		return v, nil
	default:
		return v, nil
	}
}

// decodeSecretJSON decodes input, one JSON value, with numbers kept as
// their text.
func decodeSecretJSON(input string) (any, bool) {
	dec := json.NewDecoder(strings.NewReader(input))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, false
	}
	if _, err := dec.Token(); !xerrors.Is(err, io.EOF) {
		return nil, false
	}
	return value, true
}

// encodeSecretJSON encodes value with <, > and & as they are, so a value
// that holds them reaches the tool as the user wrote it.
func encodeSecretJSON(value any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}
