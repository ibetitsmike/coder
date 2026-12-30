package cli

// This file is fork code: the hidden `coder tool` command of #719. It
// calls the tools of a Coder Agents chat through the bridge of the bash
// call that runs it, and never uses the Coder login of the CLI.

import (
	"context"
	"io"
	"os"

	"github.com/coder/coder/v2/buildinfo"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli"
	"github.com/coder/serpent"
)

func (*RootCmd) forkTool() *serpent.Command {
	handler := func(inv *serpent.Invocation) error {
		ctx, stop := inv.SignalNotifyContext(inv.Context(), StopSignals...)
		defer stop()
		dial, err := forktoolcli.BridgeDialer(inv.Environ.Get(forktoolcli.EnvBridge))
		if err != nil {
			dial = func(context.Context) (io.ReadWriteCloser, error) { return nil, err }
		}
		code := forktoolcli.Run(ctx, forktoolcli.Env{
			Stdout: inv.Stdout,
			Stderr: inv.Stderr,
			Dial:   dial,
			Inputs: forktoolcli.Inputs{
				Stdin: inv.Stdin,
				Open:  func(name string) (io.ReadCloser, error) { return os.Open(name) },
			},
			Client: forkclitool.ClientInfo{Name: "coder", Version: buildinfo.Version()},
		}, inv.Args)
		if code != forkclitool.ExitOK {
			return ExitError(code, nil)
		}
		return nil
	}
	return &serpent.Command{
		Use:   "tool",
		Short: "Call the tools of the Coder Agents chat that started this bash call.",
		// The tool's input schema defines its flags, so forktoolcli
		// parses every argument.
		RawArgs: true,
		Hidden:  true,
		Handler: handler,
		// The root answers --help itself unless a help handler is set,
		// and coder tool <name> --help needs the tool's schema.
		HelpHandler: handler,
	}
}
