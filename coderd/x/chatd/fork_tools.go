package chatd

// This file is fork code: it is the only place fork features add chat tools to
// a turn. Upstream's turn_environment.go calls appendForkTools once, so fork
// features never edit that file and an upstream sync of it stays clean.

import (
	"context"
	"slices"
	"sync"

	"charm.land/fantasy"
	"github.com/google/uuid"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprovider"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

// forkToolsOption carries the per-turn values that only turn_environment.go
// can supply. The variadic keeps every existing caller valid.
type forkToolsOption struct {
	getWorkspaceConn  func(context.Context) (workspacesdk.AgentConn, error)
	model             *chatprovider.Model
	prompt            *[]fantasy.Message
	pending           []fantasy.Message
	customAgentPolicy *customAgentToolPolicy
	workspaceMu       *sync.Mutex
	selectWorkspace   func(database.Chat)
}

// forkToolsWithWorkspaceConn hands the turn's workspace connection getter to
// the fork tools that read workspace files during a tool call.
func forkToolsWithWorkspaceConn(get func(context.Context) (workspacesdk.AgentConn, error)) forkToolsOption {
	return forkToolsOption{getWorkspaceConn: get}
}

// forkToolsWithModel hands the turn's model and prompt to the fork features
// that depend on the model or bound the prompt: view_image checks that the
// model takes images, and limitViewedImages rewrites *prompt. pending is the
// unanswered user tail that the turn appends to *prompt later, so its media
// counts toward the image budget.
func forkToolsWithModel(model chatprovider.Model, prompt *[]fantasy.Message, pending []fantasy.Message) forkToolsOption {
	return forkToolsOption{model: &model, prompt: prompt, pending: pending}
}

// forkToolsWithCustomAgentPolicy hands the turn's custom agent tool policy to
// the fork features that must follow it: the viewed-image bound leaves the
// name to a caller-supplied view_image only when the policy keeps that tool.
func forkToolsWithCustomAgentPolicy(policy *customAgentToolPolicy) forkToolsOption {
	return forkToolsOption{customAgentPolicy: policy}
}

// forkToolsWithWorkspace hands the turn's workspace mutex and the function
// that switches the turn to a newly bound workspace to the fork tools that
// bind one, so they serialize with create_workspace and the rest of the turn
// sees the binding.
func forkToolsWithWorkspace(mu *sync.Mutex, selectWorkspace func(database.Chat)) forkToolsOption {
	return forkToolsOption{workspaceMu: mu, selectWorkspace: selectWorkspace}
}

// appendForkTools returns the turn tool list plus the tools of the fork
// features enabled for this deployment. A fork feature gates on its own
// experiment with Server.experiments and a codersdk.ExperimentFork* constant,
// the way chatd gates upstream experiments, so with no fork experiment enabled
// the list is exactly the upstream list.
func (p *Server) appendForkTools(ctx context.Context, tools []fantasy.AgentTool, chat database.Chat, modelConfigID uuid.UUID, opts ...forkToolsOption) ([]fantasy.AgentTool, error) {
	var opt forkToolsOption
	for _, o := range opts {
		if o.getWorkspaceConn != nil {
			opt.getWorkspaceConn = o.getWorkspaceConn
		}
		if o.model != nil {
			opt.model = o.model
		}
		if o.prompt != nil {
			opt.prompt = o.prompt
			opt.pending = o.pending
		}
		if o.customAgentPolicy != nil {
			opt.customAgentPolicy = o.customAgentPolicy
		}
		if o.workspaceMu != nil {
			opt.workspaceMu = o.workspaceMu
			opt.selectWorkspace = o.selectWorkspace
		}
	}
	// The replay-safe spawn and message wrappers decide their own gate:
	// fork-nested-subagents, or the fork-task-tool experiment with a chat
	// that can spawn, so a standalone Task call replays idempotently too.
	// The bound applies with the experiment off too, so a chat that viewed
	// images before the experiment was turned off stays bounded. A
	// caller-supplied tool owns the name while the experiment is off, and
	// its results are not viewed images. The ownership follows the turn's
	// custom agent tool policy, which the caller resolved before this hook
	// ran, so a dynamic view_image the policy drops does not own the name.
	if opt.prompt != nil && !p.dynamicToolOwnsViewImage(chat, opt.customAgentPolicy) {
		*opt.prompt = limitViewedImages(*opt.prompt, opt.pending, opt.model)
	}
	// A workflow step child gets workflow_report before the dynamic tools,
	// so the server tool wins the name (fork-workflows).
	tools, err := p.appendWorkflowReportTool(tools, chat)
	if err != nil {
		return nil, err
	}
	tools = append(tools, p.forkWorkflowTools(ctx, chat, modelConfigID, opt.getWorkspaceConn)...)
	nested, err := p.nestedSubagentTools(ctx, chat, modelConfigID)
	if err != nil {
		return nil, err
	}
	tools = append(tools, nested...)
	if p.agentDefinitionsEnabled() {
		// The model option must resolve inside the replay-safe wrapper, which
		// wraps spawn_agent next: a replayed spawn_agent call returns the child
		// an earlier run created without re-resolving the model, so a model
		// that became unusable between the calls does not turn a replay into
		// an error.
		tools = p.withForkSpawnModel(tools, chat)
	}
	tools = p.withForkReplaySafeSpawn(tools, chat)
	if p.nestedSubagentsEnabled() {
		tools = p.withForkArchiveAgent(tools, chat)
	}
	if p.experiments.Enabled(codersdk.ExperimentForkChatTodos) {
		tools = append(tools, p.chatTodoTools(chat)...)
		tools = append(tools, p.chatTranscriptTool(chat))
		tools = append(tools, p.searchChatsTool(chat))
		tools = p.withForkWaitAgent(tools, chat)
	}
	if p.experiments.Enabled(codersdk.ExperimentForkChatWakeups) {
		tools = append(tools, p.scheduleWakeupTool(chat))
		tools = append(tools, p.waitForEventsTool(chat))
		tools = append(tools, p.notifyUserTool(chat))
	}
	if p.descendantQuestionsEnabled(chat) && !slices.ContainsFunc(tools, func(tool fantasy.AgentTool) bool {
		return tool.Info().Name == askUserQuestionToolName
	}) {
		tools = append(tools, p.newDescendantQuestionTool(chat))
	}
	// turn_environment.go gives the async question only to UI roots. An API
	// root gets it here: its owner can answer in the web UI, and the turn never
	// waits for the answer.
	if p.nestedSubagentsEnabled() && !chat.ParentChatID.Valid && !isExploreSubagentMode(chat.Mode) && !slices.ContainsFunc(tools, func(tool fantasy.AgentTool) bool {
		return tool.Info().Name == askUserQuestionToolName
	}) {
		tools = append(tools, chattool.NewAskUserQuestionTool(chattool.AskUserQuestionOptions{Async: true}))
	}
	if p.nestedSubagentsEnabled() {
		tools = p.withDescendantQuestionWait(tools, chat)
		tools = p.withForkListDescendants(tools, chat)
	}
	tools = p.withForkReplaySafeMessageAgent(tools, chat)
	tools = p.withStoredSubagentTypes(p.withComputerUseSpawnOverrides(tools), chat)
	if p.experiments.Enabled(codersdk.ExperimentForkFamilyMessages) {
		tools = append(tools, p.familyMessageTools(chat)...)
	}
	if p.experiments.Enabled(codersdk.ExperimentForkProjectTemplates) {
		tools = p.withForkProjectTemplates(tools, chat)
	}
	if p.experiments.Enabled(codersdk.ExperimentForkWorkspaceReuse) {
		tools = p.withForkWorkspaceReuse(tools, chat, opt.workspaceMu, opt.selectWorkspace)
	}
	if p.experiments.Enabled(codersdk.ExperimentForkTokenBudget) {
		tokenBudgetTools, err := p.tokenBudgetTools(ctx, chat)
		if err != nil {
			return nil, err
		}
		tools = append(tools, tokenBudgetTools...)
	}
	if p.experiments.Enabled(codersdk.ExperimentForkViewImage) && opt.model != nil {
		tools = append(tools, viewImageTool(*opt.model, opt.getWorkspaceConn))
	}
	if p.experiments.Enabled(codersdk.ExperimentForkSubagentIsolation) {
		tools = p.withForkSpawnIsolation(tools, chat)
		tools = p.withForkIsolationReport(tools, chat)
		if tools, err = p.withForkWorktreeBinding(ctx, tools, chat); err != nil {
			return nil, err
		}
	}
	// The family message wait wraps every other wait_agent wrapper, so a
	// family message also ends a wait for a child's question.
	if p.experiments.Enabled(codersdk.ExperimentForkFamilyMessages) {
		tools = p.withFamilyMessageWait(tools, chat)
	}
	// Task comes last: it captures the wrapped spawn, wait and message
	// tools after every wrapper above, so its model field resolves through
	// forkSpawnModelTool and its spawns and resumes replay safely.
	tools = p.appendTaskTool(tools, chat)
	// Ordering wraps last, so its key sits on the tool the chat loop sees.
	tools = p.withForkToolOrdering(tools)
	return tools, nil
}
