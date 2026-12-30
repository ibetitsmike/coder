package chatd

// This file is fork code: it runs the memory commands of a child chat
// through the coder tool dispatcher.

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// TestForkCLIChildMemory builds the real turn of each child and runs coder
// tool list, read_memory and the tools that change memories on it.
func TestForkCLIChildMemory(t *testing.T) {
	t.Parallel()

	// The read_memory of a root chat stays out of explore mode.
	require.False(t, exploreToolAllowed(chattool.ReadMemory(nil)))

	cases := []struct {
		name, spawn string
		want        bool
	}{
		{name: "General", spawn: `{"type":"general","prompt":"work"}`, want: true},
		{name: "Explore", spawn: `{"type":"explore","prompt":"work"}`, want: true},
		{name: "OptOut", spawn: `{"type":"general","prompt":"work","project_memory":false}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newNestedSubagentsFixture(t, codersdk.Experiments{codersdk.ExperimentForkNestedSubagents, codersdk.ExperimentForkChildMemory},
				Limits{}, withInternalTestServerTransportFactory(&aibridgeTestFactory{}))
			ctx := chatdTestContext(t)
			project := dbgen.ChatProject(t, f.db, database.ChatProject{OrganizationID: f.root.OrganizationID, OwnerID: f.root.OwnerID})
			dbgen.ChatProjectMemory(t, f.db, database.ChatProjectMemory{ProjectID: project.ID, OrganizationID: f.root.OrganizationID, CreatedBy: f.root.OwnerID, Name: "release-owner", Body: "Ask Alice."})
			require.NoError(t, f.db.UpdateChatProjectIDByID(ctx, database.UpdateChatProjectIDByIDParams{ID: f.root.ID, ProjectID: uuid.NullUUID{UUID: project.ID, Valid: true}}))
			root, err := f.db.GetChatByID(ctx, f.root.ID)
			require.NoError(t, err)

			// turn runs the bash calls of chat on its real turn environment.
			turn := func(chat database.Chat) forkCLIOrchestration {
				messages, err := f.db.GetChatMessagesByChatID(ctx, database.GetChatMessagesByChatIDParams{ChatID: chat.ID})
				require.NoError(t, err)
				env, err := f.server.buildTurnEnvironment(ctx, generationPrepareInput{Chat: chat, Messages: messages})
				require.NoError(t, err)
				t.Cleanup(env.Close)
				o := newForkCLIOrchestrationOn(ctx, t, nestedSubagentsFixture{server: f.server, db: f.db, root: chat}, env.Tools)
				o.d.Env.ActiveTools = env.ActiveTools
				return o
			}
			parent := turn(root)
			child, err := f.db.GetChatByID(ctx, uuid.MustParse(forkCLIChildOf(t, parent.call(ctx, t, "call_spawn", "coder tool spawn_agent --json '"+tc.spawn+"'"))))
			require.NoError(t, err)

			o := turn(child)
			snap, err := o.d.snapshot()
			require.NoError(t, err)
			listed := forkCLITestListed(t, snap, forkCLIShellDetached)
			read := o.call(ctx, t, "call_read", "coder tool read_memory --name release-owner")
			if tc.want {
				require.Contains(t, listed, chattool.ReadMemoryToolName)
				require.Equal(t, "Ask Alice.", forkCLIResultJSON(t, read)["body"])
			} else {
				require.NotContains(t, listed, chattool.ReadMemoryToolName)
				require.Equal(t, forkclitool.ErrorUnknownTool, read.Result.Error.Code)
			}
			for _, name := range []string{chattool.SaveMemoryToolName, chattool.DeleteMemoryToolName, chattool.ConsolidateMemoryToolName} {
				require.NotContains(t, listed, name)
				out := o.call(ctx, t, "call_"+name, "coder tool "+name+` --json '{"name":"release-owner","description":"d","body":"b"}'`)
				require.NotNil(t, out.Result.Error, name)
				require.Equal(t, forkclitool.ErrorUnknownTool, out.Result.Error.Code, name)
			}
		})
	}
}
