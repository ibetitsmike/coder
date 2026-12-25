package chatd

import (
	"context"
	"encoding/json"
	"strings"

	"charm.land/fantasy"
	"github.com/google/uuid"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatadvisor"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// forkAdvisorUses counts the advisor uses of the current turn as
// currentTurnAdvisorUses does, and adds the advisor calls that bash ran as
// control actions, whose results in the history carry the bash name.
func (p *Server) forkAdvisorUses(ctx context.Context, logger slog.Logger, chatID uuid.UUID, messages []database.ChatMessage) (int, error) {
	uses, err := currentTurnAdvisorUses(ctx, logger, messages)
	if err != nil {
		return 0, err
	}
	turn := forkCLIControlVisibleRows(messages[currentTurnStartIndex(messages):])
	calls := forkCLIControlPauses(turn, map[string]struct{}{chatadvisor.ToolName: {}})
	// The callback takes no call, so every completed one is visited.
	_, _, err = forkCLIControlPaused(ctx, p.db, chatID, calls, func(_ forkCLIControlPause, call forkdb.ChatNestedCall) bool {
		if forkCLIAdvisorUsed(call.Result.RawMessage) {
			uses++
		}
		return false
	})
	if err != nil {
		return 0, err
	}
	return uses, nil
}

// forkCLIAdvisorUsed reports whether the completed journal result of an
// advisor call used up a call of the turn. A failed run and a call over the
// limit did not. A result that does not say so counts, as in
// currentTurnAdvisorUses, and that includes one whose content was purged.
func forkCLIAdvisorUsed(result json.RawMessage) bool {
	var call forkclitool.CallResult
	if err := json.Unmarshal(result, &call); err != nil {
		return true
	}
	var text strings.Builder
	for _, content := range call.Content {
		_, _ = text.WriteString(content.Text)
	}
	var answer chatadvisor.AdvisorResult
	if err := json.Unmarshal([]byte(text.String()), &answer); err != nil {
		return true
	}
	return answer.Type != chatadvisor.ResultTypeError && answer.Type != chatadvisor.ResultTypeLimitReached
}

// forkCLIControlBashKey holds the bash call of a control action, so a tool
// that looks for its own call in the conversation can find the bash call
// that stands for it there.
type forkCLIControlBashKey struct{}

type forkCLIControlBash struct {
	innerID string
	bashID  string
}

// withForkCLIControlBash returns ctx for the control action innerID that
// the bash call bashID runs.
func withForkCLIControlBash(ctx context.Context, innerID, bashID string) context.Context {
	return context.WithValue(ctx, forkCLIControlBashKey{}, forkCLIControlBash{innerID: innerID, bashID: bashID})
}

// forkCLIControlBashID returns the bash call that runs the control action
// innerID under ctx.
func forkCLIControlBashID(ctx context.Context, innerID string) (string, bool) {
	c, ok := ctx.Value(forkCLIControlBashKey{}).(forkCLIControlBash)
	if !ok || innerID == "" || c.innerID != innerID || c.bashID == "" {
		return "", false
	}
	return c.bashID, true
}

// forkCLIAdvisorTool is the advisor tool. Run as `coder tool advisor`, its
// call is the bash call in the conversation, so the advisor would see that
// call as interrupted instead of as the call it answers. The snapshot of
// such a run names the bash call by the advisor call's ID.
func forkCLIAdvisorTool(opts chatadvisor.ToolOptions) fantasy.AgentTool {
	return forkCLIAdvisor{AgentTool: chatadvisor.Tool(opts), opts: opts}
}

type forkCLIAdvisor struct {
	fantasy.AgentTool
	opts chatadvisor.ToolOptions
}

func (t forkCLIAdvisor) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	bashID, ok := forkCLIControlBashID(ctx, call.ID)
	if !ok || t.opts.GetConversationSnapshot == nil {
		return t.AgentTool.Run(ctx, call)
	}
	opts := t.opts
	opts.GetConversationSnapshot = func() []fantasy.Message {
		return forkCLIRenameToolCall(t.opts.GetConversationSnapshot(), bashID, call.ID)
	}
	return chatadvisor.Tool(opts).Run(ctx, call)
}

// forkCLIRenameToolCall returns a copy of msgs in which the call from and
// its results are named to.
func forkCLIRenameToolCall(msgs []fantasy.Message, from, to string) []fantasy.Message {
	out := make([]fantasy.Message, 0, len(msgs))
	for _, msg := range msgs {
		parts := make([]fantasy.MessagePart, 0, len(msg.Content))
		for _, part := range msg.Content {
			if c, ok := fantasy.AsMessagePart[fantasy.ToolCallPart](part); ok && c.ToolCallID == from {
				c.ToolCallID = to
				part = c
			} else if r, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part); ok && r.ToolCallID == from {
				r.ToolCallID = to
				part = r
			}
			parts = append(parts, part)
		}
		msg.Content = parts
		out = append(out, msg)
	}
	return out
}
