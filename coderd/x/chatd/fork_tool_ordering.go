package chatd

// This file is fork code: it declares how each built-in tool behaves on
// replay and how its calls in one step are ordered, and it orders the
// subagent calls of one step that name the same child (fork-tool-ordering).

import (
	"context"
	"encoding/json"
	"fmt"

	"charm.land/fantasy"

	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/codersdk"
)

// forkToolReplay says what happens when a call runs again after a crash or
// a disconnect left its result unrecorded.
type forkToolReplay string

const (
	// forkReplayReadOnly calls change nothing, so a replay is harmless.
	forkReplayReadOnly forkToolReplay = "read_only"
	// forkReplayIdempotent calls converge: a second call finds the state
	// the first one left and changes nothing more.
	forkReplayIdempotent forkToolReplay = "idempotent"
	// forkReplayCallID calls record their effect under the tool-call ID,
	// so a replay of the same call returns the first effect. A replay of a
	// notify_user call whose first run stopped before it recorded the send
	// returns an unknown outcome and sends nothing. A replay of attach_file
	// reads the workspace file first, so it fails when that file is gone,
	// and the chat keeps the stored one. A replay of edit_memory returns an
	// unknown outcome when the memory changed after the call, unless that
	// change is its own (chattool.EditProjectMemory). The ID is
	// deterministic only when the provider gave the call an ID that is
	// unique in its step. Without one, schedule_wakeup, wait_for_events,
	// message_family_chat and notify_user refuse the call, and the other
	// tools of this class run it at least once, except that edit_memory
	// still reports a replay of an applied edit as unknown.
	forkReplayCallID forkToolReplay = "call_id"
	// forkReplayAtLeastOnce calls repeat their effect on replay.
	forkReplayAtLeastOnce forkToolReplay = "at_least_once"
)

// forkToolOrdering says how the calls of a tool in one step are ordered.
type forkToolOrdering string

const (
	// forkOrderConcurrent calls run alongside every other concurrent call.
	forkOrderConcurrent forkToolOrdering = "concurrent"
	// forkOrderSerial calls run after the concurrent calls, in call order.
	forkOrderSerial forkToolOrdering = "serial"
	// forkOrderKeyed calls run concurrently, except that calls with the
	// same key run in call order.
	forkOrderKeyed forkToolOrdering = "keyed"
)

// forkToolDeclaration holds the two independent properties of a tool.
// orderKey returns the key of a call when ordering is forkOrderKeyed.
type forkToolDeclaration struct {
	replay   forkToolReplay
	ordering forkToolOrdering
	orderKey func(input string) string
}

// forkToolDeclarations covers every built-in tool. Dynamic and MCP tools
// are not listed: their client or server decides their behavior, and they
// run concurrently and at least once.
var forkToolDeclarations = map[string]forkToolDeclaration{
	"read_file":            {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	"write_file":           {replay: forkReplayCallID, ordering: forkOrderConcurrent},
	"edit_files":           {replay: forkReplayCallID, ordering: forkOrderConcurrent},
	"execute":              {replay: forkReplayCallID, ordering: forkOrderConcurrent},
	"process_output":       {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	"process_list":         {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	"process_signal":       {replay: forkReplayAtLeastOnce, ordering: forkOrderConcurrent},
	"attach_file":          {replay: forkReplayCallID, ordering: forkOrderConcurrent},
	"ask_user_question":    {replay: forkReplayIdempotent, ordering: forkOrderConcurrent},
	"list_templates":       {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	"request_workspace":    {replay: forkReplayIdempotent, ordering: forkOrderConcurrent},
	listWorkspacesToolName: {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	"read_template":        {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	"create_workspace":     {replay: forkReplayIdempotent, ordering: forkOrderConcurrent},
	"start_workspace":      {replay: forkReplayIdempotent, ordering: forkOrderConcurrent},
	"stop_workspace":       {replay: forkReplayIdempotent, ordering: forkOrderConcurrent},
	"open_preview":         {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	"propose_plan":         {replay: forkReplayAtLeastOnce, ordering: forkOrderConcurrent},
	"manage_automations":   {replay: forkReplayAtLeastOnce, ordering: forkOrderConcurrent},
	"read_skill":           {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	"read_skill_file":      {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	"read_memory":          {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	"save_memory":          {replay: forkReplayIdempotent, ordering: forkOrderConcurrent},
	"edit_memory":          {replay: forkReplayCallID, ordering: forkOrderSerial},
	"delete_memory":        {replay: forkReplayIdempotent, ordering: forkOrderConcurrent},
	"consolidate_memory":   {replay: forkReplayIdempotent, ordering: forkOrderConcurrent},
	"advisor":              {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	"find_tools":           {replay: forkReplayIdempotent, ordering: forkOrderSerial},
	"computer":             {replay: forkReplayAtLeastOnce, ordering: forkOrderSerial},
	"web_search":           {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	spawnAgentToolName:     {replay: forkReplayCallID, ordering: forkOrderConcurrent},
	taskToolName:           {replay: forkReplayCallID, ordering: forkOrderConcurrent},
	"list_subagent_models": {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	"list_agents":          {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	messageAgentToolName:   {replay: forkReplayCallID, ordering: forkOrderKeyed, orderKey: forkSubagentOrderKey},
	"wait_agent":           {replay: forkReplayReadOnly, ordering: forkOrderKeyed, orderKey: forkSubagentOrderKey},
	"interrupt_agent":      {replay: forkReplayIdempotent, ordering: forkOrderKeyed, orderKey: forkSubagentOrderKey},
	"archive_agent":        {replay: forkReplayIdempotent, ordering: forkOrderSerial},
	"acp_spawn_agent":      {replay: forkReplayCallID, ordering: forkOrderConcurrent},
	"acp_wait_agent":       {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	"acp_message_agent":    {replay: forkReplayCallID, ordering: forkOrderConcurrent},
	"acp_interrupt_agent":  {replay: forkReplayIdempotent, ordering: forkOrderConcurrent},
	"todo_write":           {replay: forkReplayIdempotent, ordering: forkOrderConcurrent},
	"todo_read":            {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	"read_chat_transcript": {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	"search_chats":         {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	"chat_history":         {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	recallToolName:         {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	"notes":                {replay: forkReplayCallID, ordering: forkOrderSerial},
	"new_context":          {replay: forkReplayIdempotent, ordering: forkOrderSerial},
	"view_image":           {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	saveChatFileToolName:   {replay: forkReplayAtLeastOnce, ordering: forkOrderConcurrent},
	"schedule_wakeup":      {replay: forkReplayCallID, ordering: forkOrderConcurrent},
	"wait_for_events":      {replay: forkReplayCallID, ordering: forkOrderSerial},
	"notify_user":          {replay: forkReplayCallID, ordering: forkOrderSerial},
	"message_family_chat":  {replay: forkReplayCallID, ordering: forkOrderSerial},
	"list_family_chats":    {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	"run_workflow":         {replay: forkReplayCallID, ordering: forkOrderSerial},
	"await_workflow":       {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	"list_workflows":       {replay: forkReplayReadOnly, ordering: forkOrderConcurrent},
	workflowReportToolName: {replay: forkReplayIdempotent, ordering: forkOrderConcurrent},
}

// forkSubagentOrderKey keys a subagent call by the child it names. A call
// that does not parse gets no key and fails on its own.
func forkSubagentOrderKey(input string) string {
	var args struct {
		ChatID string `json:"chat_id"`
	}
	if err := json.Unmarshal([]byte(input), &args); err != nil {
		return ""
	}
	id, err := parseSubagentToolChatID(args.ChatID)
	if err != nil {
		return ""
	}
	return "subagent:" + id.String()
}

// forkOrderedTool gives a keyed tool its order key, so the chat loop runs
// the calls of one step that share a key in call order.
type forkOrderedTool struct {
	fantasy.AgentTool
	orderKey func(input string) string
}

func (t forkOrderedTool) ToolCallOrderKey(input string) string {
	return t.orderKey(input)
}

// forkOrderedWaitAgentTool refuses to wait when the last message_agent call
// to the same child in this step failed. The child still holds the reply
// to an earlier message, and returning it would report the failed message
// as answered.
type forkOrderedWaitAgentTool struct {
	forkOrderedTool
}

func (t forkOrderedWaitAgentTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	prior := chatloop.PriorOrderedToolResults(ctx)
	for i := len(prior) - 1; i >= 0; i-- {
		if prior[i].ToolName != messageAgentToolName {
			continue
		}
		if failed, ok := prior[i].Result.(fantasy.ToolResultOutputContentError); ok {
			return fantasy.NewTextErrorResponse(fmt.Sprintf(
				"%s to this agent failed earlier in this step, so %s did not wait: %v",
				messageAgentToolName, "wait_agent", failed.Error,
			)), nil
		}
		break
	}
	return t.forkOrderedTool.Run(ctx, call)
}

// withForkToolOrdering gives the keyed tools their order keys. It runs
// after every other subagent wrapper, so the key sits on the outermost
// tool the chat loop sees.
func (p *Server) withForkToolOrdering(tools []fantasy.AgentTool) []fantasy.AgentTool {
	if !p.experiments.Enabled(codersdk.ExperimentForkToolOrdering) {
		return tools
	}
	for i, tool := range tools {
		name := tool.Info().Name
		decl, ok := forkToolDeclarations[name]
		if !ok || decl.ordering != forkOrderKeyed {
			continue
		}
		ordered := forkOrderedTool{AgentTool: tool, orderKey: decl.orderKey}
		if name == "wait_agent" {
			tools[i] = forkOrderedWaitAgentTool{forkOrderedTool: ordered}
			continue
		}
		tools[i] = ordered
	}
	return tools
}
