package forkclicommand

import (
	"encoding/json"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli"
)

// ParseInvocation parses one literal coder tool command and finds its
// subcommand or tool, like the CLI does with the same words. Parse the
// flags of help, list and whoami with forktoolcli.ParseOptions, and those of
// a tool with ParseCall once its schema is known.
func ParseInvocation(command string) (forktoolcli.Invocation, error) {
	args, err := Parse(command)
	if err != nil {
		return forktoolcli.Invocation{}, err
	}
	return forktoolcli.ParseInvocation(args)
}

// ParseCall parses the flags of a tool invocation against the tool's input
// schema, like the CLI does, but reads no input: --json takes only an inline
// object, and --json - and --json @file fail with a usage error.
func ParseCall(schema json.RawMessage, invocation forktoolcli.Invocation) (forktoolcli.Call, error) {
	if invocation.Kind != forktoolcli.KindTool {
		return forktoolcli.Call{}, forkclitool.NewError(forkclitool.ErrorInternal,
			"ParseCall needs a tool invocation, not "+string(invocation.Kind))
	}
	return forktoolcli.ParseCall(schema, invocation.Args, forktoolcli.Inputs{})
}
