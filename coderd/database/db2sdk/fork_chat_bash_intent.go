package db2sdk

import (
	"bytes"
	"encoding/json"

	"github.com/coder/coder/v2/codersdk"
)

// forkBashToolName is the shell tool of a chat (fork issue #717).
const forkBashToolName = "bash"

// forkBashIntentArgs returns the args of a bash call with its description
// repeated as model_intent. A client that does not know bash shows the
// generic tool card, which takes its label from model_intent. The stored args
// and the tool's schema do not have the field. Args without a description, or
// with a model_intent of their own, are returned as they are.
func forkBashIntentArgs(part codersdk.ChatMessagePart) json.RawMessage {
	suffix, ok := forkBashIntentSuffix(part)
	if !ok {
		return part.Args
	}
	args, ok := bytes.CutSuffix(bytes.TrimSpace(part.Args), []byte("}"))
	if !ok {
		return part.Args
	}
	return append(bytes.Clone(args), suffix...)
}

// ForkBashStoredArgs returns the args of a part from ChatMessage without the
// model_intent that ChatMessage added, for a reader that is a model. It takes
// the args as ChatMessage returned them, not as an API response encodes them.
func ForkBashStoredArgs(part codersdk.ChatMessagePart) json.RawMessage {
	var input struct {
		Description string `json:"description"`
	}
	if !forkIsBashCall(part) || json.Unmarshal(part.Args, &input) != nil {
		return part.Args
	}
	args, ok := bytes.CutSuffix(part.Args, forkBashIntentField(input.Description))
	if !ok {
		return part.Args
	}
	return append(bytes.Clone(args), '}')
}

func forkIsBashCall(part codersdk.ChatMessagePart) bool {
	return part.Type == codersdk.ChatMessagePartTypeToolCall && part.ToolName == forkBashToolName
}

func forkBashIntentSuffix(part codersdk.ChatMessagePart) ([]byte, bool) {
	if !forkIsBashCall(part) {
		return nil, false
	}
	var input map[string]json.RawMessage
	if json.Unmarshal(part.Args, &input) != nil {
		return nil, false
	}
	if _, ok := input["model_intent"]; ok {
		return nil, false
	}
	var description string
	if json.Unmarshal(input["description"], &description) != nil || description == "" {
		return nil, false
	}
	return forkBashIntentField(description), true
}

// forkBashIntentField is the end of the args that forkBashIntentArgs writes.
func forkBashIntentField(description string) []byte {
	// A string always marshals.
	value, _ := json.Marshal(description)
	return append(append([]byte(`,"model_intent":`), value...), '}')
}
