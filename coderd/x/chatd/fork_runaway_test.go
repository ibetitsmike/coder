package chatd_test

import (
	"database/sql"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// TestForkRunawayTurn runs a turn that repeats one call. The detection
// records it only with the experiment, and the model gets the same requests
// either way.
func TestForkRunawayTurn(t *testing.T) {
	t.Parallel()
	const calls = 15
	run := func(settings forkdb.UpsertChatOrganizationRunawaySettingsParams, experiments ...codersdk.Experiment) (metrics map[string]float64, request string) {
		db, ps := dbtestutil.NewDB(t)
		ctx := testutil.Context(t, testutil.WaitLong)
		var steps atomic.Int32
		var last atomic.Value
		openAIURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
			if !req.Stream {
				return chattest.OpenAINonStreamingResponse("title")
			}
			var text strings.Builder
			for _, message := range req.Messages {
				_, _ = fmt.Fprintf(&text, "%s: %s\n", message.Role, message.Content)
			}
			last.Store(text.String())
			if steps.Add(1) <= calls {
				return chattest.OpenAIStreamingResponse(chattest.OpenAIToolCallChunk("list_templates", `{}`))
			}
			return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("Done.")...)
		})
		user, org, model := seedChatDependenciesWithProvider(t, db, "openai-compat", openAIURL)
		fdb, err := forkdb.From(db)
		require.NoError(t, err)
		settings.OrganizationID = org.ID
		_, err = fdb.UpsertChatOrganizationRunawaySettings(ctx, settings)
		require.NoError(t, err)
		reg := prometheus.NewRegistry()
		server := newActiveTestServer(t, db, ps, func(cfg *chatd.Config) {
			cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(chattest.NewMockAIBridgeTransport(t, openAIURL))
			cfg.Experiments = append(codersdk.Experiments{codersdk.ExperimentForkVersionedParts}, experiments...)
			cfg.PrometheusRegistry = reg
		})
		chat, err := server.CreateChat(ctx, chatd.CreateOptions{
			OrganizationID: org.ID, OwnerID: user.ID, Title: "loop", ModelConfigID: model.ID,
			InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("Loop.")},
		})
		require.NoError(t, err)
		waitForChatStatus(ctx, t, db, chat.ID, database.ChatStatusWaiting)
		require.NoError(t, server.Close())
		families, err := reg.Gather()
		require.NoError(t, err)
		metrics = map[string]float64{}
		for _, family := range families {
			for _, metric := range family.GetMetric() {
				labels := family.GetName()
				for _, label := range metric.GetLabel() {
					labels += " " + label.GetValue()
				}
				if value := metric.GetCounter().GetValue() + metric.GetHistogram().GetSampleSum(); value > 0 && strings.HasPrefix(labels, "coderd_chatd_runaway_") {
					metrics[labels] = value
				}
			}
		}
		return metrics, last.Load().(string)
	}

	on, request := run(forkdb.UpsertChatOrganizationRunawaySettingsParams{}, codersdk.ExperimentForkRunawayGuard)
	require.Equal(t, map[string]float64{
		"coderd_chatd_runaway_total would_hint true same_result":    1,
		"coderd_chatd_runaway_turn_max_repeats true same_result":    calls,
		"coderd_chatd_runaway_turn_max_repeats true no_new_command": calls - 1,
	}, on)
	off, withoutGuard := run(forkdb.UpsertChatOrganizationRunawaySettingsParams{})
	require.Empty(t, off)
	require.Equal(t, withoutGuard, request, "the model sees nothing of the detection")

	lower, _ := run(forkdb.UpsertChatOrganizationRunawaySettingsParams{SameResultPause: sql.NullInt32{Int32: calls, Valid: true}}, codersdk.ExperimentForkRunawayGuard)
	require.InDelta(t, 1, lower["coderd_chatd_runaway_total would_pause true same_result"], 0)
	stopped, _ := run(forkdb.UpsertChatOrganizationRunawaySettingsParams{Mode: sql.NullString{String: "off", Valid: true}}, codersdk.ExperimentForkRunawayGuard)
	require.Empty(t, stopped)
}
