package chatd_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
)

const (
	forkSkipNote    = "The user left the MCP server"
	forkSkipRefusal = "not available in this turn: `GitHub`: the user left it out for this message."
)

// TestForkMCPSkip sends a message without GitHub, which has connected again
// before the turn runs.
func TestForkMCPSkip(t *testing.T) {
	t.Parallel()

	t.Run("LeavesServerOutOfOneTurn", func(t *testing.T) {
		t.Parallel()

		run := startForkAvailabilityChat(t, codersdk.ExperimentsKnown, func(run *forkAvailabilityRun, n int) chattest.OpenAIResponse {
			switch n {
			case 2:
				// The worker prepares the step again for the retry.
				return chattest.OpenAIRateLimitResponse()
			case 3:
				return forkAvailabilityBash(t, `coder tool list`)
			case 4:
				return forkAvailabilityBash(t, `coder tool gh__ping --help`)
			case 5:
				return forkAvailabilityBash(t, `coder tool gh__ping --json '{"input":"five"}'`)
			case 6:
				return forkAvailabilityBash(t, `coder tool flaky__ping --json '{"input":"six"}'`)
			case 8:
				return forkAvailabilityBash(t, `coder tool gh__ping --json '{"input":"eight"}'`)
			default:
				return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
			}
		})
		noticesBefore := run.notices(t)
		run.signIn(t)
		run.flakyUp.Store(true)
		calls := run.githubCalls.Load()
		otherOrg := dbgen.Organization(t, run.db, database.Organization{})
		otherID := dbgen.MCPServerConfig(t, run.db, database.MCPServerConfig{OrganizationID: otherOrg.ID, DisplayName: "Other"}).ID
		configs, err := run.db.GetForcedMCPServerConfigsByOrganization(run.ctx, run.chat.OrganizationID)
		require.NoError(t, err)
		require.Len(t, configs, 1)

		run.send(t, run.githubID, run.githubID, configs[0].ID, otherID, uuid.New())
		require.Equal(t, calls, run.githubCalls.Load(), "a skipped server is not contacted")
		require.Equal(t, noticesBefore, run.notices(t), "a skipped server is not reported as failed")
		notes := run.notes(t)
		require.Len(t, notes, 7)
		require.Equal(t, make([]string, 6), notes[1:])
		requests := run.requests.all()
		for i, req := range requests[1:] {
			body := string(req.RawBody)
			require.Equal(t, 1, strings.Count(body, forkSkipNote), "request %d", i+2)
			require.Contains(t, body, forkSkipNote+" `GitHub` out of the current turn, so its tools are not available")
		}
		require.True(t, openAIMessagesContain(requests[3].Messages, "healthy__ping"))
		require.False(t, openAIMessagesContain(requests[3].Messages, "gh__ping"), "coder tool list leaves the server out")
		require.Equal(t, 1, forkSchemaToolResults(recordOpenAIRequest(t, &requests[4]), forkSkipRefusal), "--help")
		require.Equal(t, 2, forkSchemaToolResults(recordOpenAIRequest(t, &requests[5]), forkSkipRefusal), "call")
		require.True(t, openAIMessagesContain(requests[6].Messages, "flaky pong: six"), "a required server stays")

		// The chat keeps its selection, so the next message has GitHub again.
		run.send(t)
		requests = run.requests.all()
		require.Len(t, requests, 9)
		require.True(t, openAIMessagesContain(requests[8].Messages, "gh pong: eight"))
		require.False(t, openAIMessagesContain(requests[7].Messages, forkSkipNote))
	})

	t.Run("ExperimentOff", func(t *testing.T) {
		t.Parallel()

		experiments := slices.DeleteFunc(slices.Clone(codersdk.ExperimentsKnown), func(e codersdk.Experiment) bool {
			return e == codersdk.ExperimentForkMCPAvailability
		})
		run := startForkAvailabilityChat(t, experiments, func(_ *forkAvailabilityRun, n int) chattest.OpenAIResponse {
			if n == 2 {
				return forkAvailabilityBash(t, `coder tool gh__ping --json '{"input":"two"}'`)
			}
			return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
		})
		run.signIn(t)
		run.send(t, run.githubID)
		requests := run.requests.all()
		require.Len(t, requests, 3)
		require.True(t, openAIMessagesContain(requests[2].Messages, "gh pong: two"))
		for _, msg := range chatMessages(run.ctx, t, run.db, run.chat.ID) {
			require.NotContains(t, string(msg.Content.RawMessage), string(codersdk.ChatMessagePartTypeHookContext))
		}
	})
}
