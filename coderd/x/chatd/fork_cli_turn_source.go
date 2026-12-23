package chatd

// This file is fork code for issue #729. It sets the CLI runtime of every
// ordinary chat step: the model sees bash and attach_file, and every other
// tool is a `coder tool` command.

import (
	"context"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/mcpclient"
)

// forkInitCLITools installs the production turn source when on is set. New
// calls it with Config.ForkCLITools.
//
//nolint:revive // on is Config.ForkCLITools, the one switch of #729.
func (p *Server) forkInitCLITools(on bool) {
	if on {
		p.forkCLITurnSource = p.forkCLIProductionTurn()
	}
}

// forkCLIProductionTurn returns the turn source of a server. Each step of a
// chat gets the projected tools, the snapshot of its unprojected tools, the
// control runtime and the script runtime, which share one dispatcher. A
// computer-use chat keeps its flat tools. So does a step that a process
// started before this one wrote with a call to a name the projection hides,
// so the call runs once on the tools it was made for. The next step of that
// chat is a CLI step.
func (p *Server) forkCLIProductionTurn() func(context.Context, *turnEnvironment) (*forkCLITurn, error) {
	warned := newForkCLISchemaWarnings()
	started := p.clock.Now()
	return func(_ context.Context, env *turnEnvironment) (*forkCLITurn, error) {
		if forkCLIComputerUse(env.Chat) {
			return nil, nil
		}
		unprojected := *env
		unprojected.Tools = forkCLINameBashInQuestions(env.Tools)
		proj := buildForkCLICatalog(unprojected, env.forkMCPSources).project()
		legacy, err := forkCLILegacyFlatStep(env.Messages, proj, started)
		if err != nil {
			return nil, err
		}
		if legacy {
			return nil, nil
		}
		d := forkCLIDispatcher{
			Env:          unprojected,
			MCPSources:   env.forkMCPSources,
			Classify:     forkCLIClassifyTool,
			Logger:       p.logger,
			Clock:        p.clock,
			schemaWarned: warned,
		}
		snap, err := d.snapshot()
		if err != nil {
			return nil, err
		}
		*env = unprojected
		env.Tools, env.ActiveTools, env.ProviderTools = proj.Tools, proj.ActiveTools, proj.ProviderTools
		// The model reaches a dynamic tool only through bash, so a flat call
		// to one runs as a local call and gets the not active answer, not a
		// park. The dispatcher keeps the names for the `coder tool` client
		// route.
		env.DynamicToolNames = nil
		return &forkCLITurn{
			snap: snap,
			// The snapshot decides what the shell may run: a turn without
			// an active execute gets restricted bash, which runs only
			// `coder tool` commands. Hooks decide the rest.
			admit:   forkCLIAllowShell,
			control: &forkCLIControlRuntime{Dispatcher: d},
			script:  &forkCLIScriptRuntime{Dispatcher: d, Journal: &forkCLIJournalScope{}},
		}, nil
	}
}

// forkCLIAllowShell is the shell policy of a production turn. It admits
// every input, so the snapshot and the hooks decide.
func forkCLIAllowShell(forkCLIShellInput) error { return nil }

// forkCLIComputerUse reports whether chat is a computer-use chat, whose
// tools stay flat.
func forkCLIComputerUse(chat database.Chat) bool {
	return chat.Mode.Valid && chat.Mode.ChatMode == database.ChatModeComputerUse
}

// forkCLILegacyFlatStep reports whether the last assistant message of
// messages was created before started and has an unanswered call to a name
// that proj does not offer. Such a step was written by a flat server, so it
// runs on the flat tools. An unanswered attach_file alone is not a legacy
// step, because the projection offers it.
func forkCLILegacyFlatStep(messages []database.ChatMessage, proj forkCLIProjection, started time.Time) (bool, error) {
	calls, answered, messageID, err := lastStepToolCalls(messages)
	if err != nil || len(calls) == 0 {
		return false, err
	}
	i := slices.IndexFunc(messages, func(msg database.ChatMessage) bool { return msg.ID == messageID })
	if i < 0 || !messages[i].CreatedAt.Before(started) {
		return false, nil
	}
	names := make(map[string]bool, len(proj.Tools)+len(proj.ProviderTools))
	for _, tool := range proj.Tools {
		names[tool.Info().Name] = true
	}
	for _, provider := range proj.ProviderTools {
		names[provider.Definition.GetName()] = true
		if provider.Runner != nil {
			names[provider.Runner.Info().Name] = true
		}
	}
	for _, call := range calls {
		if !answered[call.ToolCallID] && !names[call.ToolName] {
			return true, nil
		}
	}
	return false, nil
}

// forkCLIMCPSources names the source of the inline and internal MCP
// servers of a turn, for buildForkCLICatalog.
func forkCLIMCPSources(inline []mcpclient.Server, internal []mcpclient.InProcessServer) map[uuid.UUID]forkCLISource {
	sources := make(map[uuid.UUID]forkCLISource, len(inline)+len(internal))
	for _, srv := range inline {
		sources[srv.ID] = forkCLISourceMCPInline
	}
	for _, srv := range internal {
		sources[srv.ID] = forkCLISourceMCPInternal
	}
	return sources
}

// forkCLIReserveBash adds the projected bash tool to the names a dynamic
// tool may not take when the server has a CLI runtime, so a client tool
// named bash cannot shadow it.
func (p *Server) forkCLIReserveBash(names []string) []string {
	if p.forkCLITurnSource == nil {
		return names
	}
	return append(names, forkCLIBashToolName)
}

// forkCLICompactionTools makes the tool definitions of the compaction call
// the projected ones, so the summary call offers the tools of the step.
func forkCLICompactionTools(env turnEnvironment) turnEnvironment {
	if env.Compaction == nil {
		return env
	}
	compaction := *env.Compaction
	compaction.Options.ToolDefinitions = chatloop.BuildToolDefinitions(env.Tools, env.ActiveTools, env.ProviderTools)
	env.Compaction = &compaction
	return env
}
