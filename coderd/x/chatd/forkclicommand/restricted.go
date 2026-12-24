package forkclicommand

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli"
)

// The CLI's parse errors quote arguments, flag values and schema fields. The
// restricted wrappers keep the error code and replace the message with fixed
// guidance, so an error never echoes user arguments or schema contents.
const (
	invocationUsage = "the arguments after coder tool are not valid: run coder tool list, coder tool whoami or coder tool <tool> [flags], and see coder tool --help"
	optionsUsage    = "the flags are not valid: list and whoami take only --output text|json and --help"
	callUsage       = "the tool's flags are not valid: set the input with --<field> flags or one inline --json object, and run coder tool <tool> --help for the tool's flags; --json - and --json @file are not available here"
	schemaInternal  = "the tool's input schema cannot be turned into flags"
	parseInternal   = "the command could not be parsed"
)

var callTooLarge = fmt.Sprintf("the inline --json input is larger than %d bytes", forkclitool.MaxHelloBytes)

// ParseInvocation parses one literal coder tool command and finds its
// subcommand or tool, like the CLI does with the same words. Then parse the
// flags with ParseOptions or, once the tool's schema is known, ParseCall.
func ParseInvocation(command string) (forktoolcli.Invocation, error) {
	args, err := Parse(command)
	if err != nil {
		// Parse errors are already safe and carry the syntax position.
		return forktoolcli.Invocation{}, err
	}
	invocation, err := forktoolcli.ParseInvocation(args)
	if err != nil {
		return forktoolcli.Invocation{}, safeError(err, invocationUsage)
	}
	return invocation, nil
}

// ParseOptions parses the flags of a help, list or whoami invocation like
// the CLI does. Help ignores its flags, so it always succeeds.
func ParseOptions(invocation forktoolcli.Invocation) (forktoolcli.Options, error) {
	switch invocation.Kind {
	case forktoolcli.KindHelp:
		return forktoolcli.Options{Output: forktoolcli.OutputText, Help: true}, nil
	case forktoolcli.KindList, forktoolcli.KindWhoami:
		options, err := forktoolcli.ParseOptions(invocation.Args)
		if err != nil {
			return forktoolcli.Options{}, safeError(err, optionsUsage)
		}
		return options, nil
	default:
		return forktoolcli.Options{}, forkclitool.NewError(forkclitool.ErrorInternal,
			"ParseOptions needs a help, list or whoami invocation; use ParseCall for a tool")
	}
}

// ParseCall parses the flags of a tool invocation against the tool's input
// schema, like the CLI does, but reads no input: --json takes only an inline
// object, and --json - and --json @file fail with a usage error.
func ParseCall(schema json.RawMessage, invocation forktoolcli.Invocation) (forktoolcli.Call, error) {
	if invocation.Kind != forktoolcli.KindTool {
		return forktoolcli.Call{}, forkclitool.NewError(forkclitool.ErrorInternal,
			"ParseCall needs a tool invocation; use ParseOptions for help, list and whoami")
	}
	call, err := forktoolcli.ParseCall(schema, invocation.Args, forktoolcli.Inputs{})
	if err != nil {
		return forktoolcli.Call{}, safeError(err, callUsage)
	}
	return call, nil
}

// safeError keeps the code of err and drops its message.
func safeError(err error, usage string) error {
	cerr, ok := errors.AsType[*forkclitool.Error](err)
	if !ok {
		return forkclitool.NewError(forkclitool.ErrorInternal, parseInternal)
	}
	switch cerr.Code {
	case forkclitool.ErrorUsage:
		return forkclitool.NewError(cerr.Code, usage)
	case forkclitool.ErrorTooLarge:
		return forkclitool.NewError(cerr.Code, callTooLarge)
	case forkclitool.ErrorInternal:
		return forkclitool.NewError(cerr.Code, schemaInternal)
	default:
		return forkclitool.NewError(cerr.Code, parseInternal)
	}
}
