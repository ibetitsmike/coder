package chatd

// This file is fork code: it runs the memory commands of a child chat
// through the coder tool dispatcher.

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// TestForkCLIChildMemory builds the real turn of each child and runs coder
// tool list and the memory tools on it, as whole bash calls and from a
// script.
func TestForkCLIChildMemory(t *testing.T) {
	t.Parallel()

	// The memory tools of a root chat stay out of explore mode.
	require.False(t, exploreToolAllowed(chattool.ReadMemory(nil)))
	require.False(t, exploreToolAllowed(chattool.EditMemory(nil, "")))

	cases := []struct {
		name, spawn string
		plan        bool
		// reads and writes say which memory tools the child has.
		reads, writes bool
	}{
		{name: "General", spawn: `{"type":"general","prompt":"work"}`, reads: true, writes: true},
		{name: "Explore", spawn: `{"type":"explore","prompt":"work"}`, reads: true},
		{name: "PlanMode", spawn: `{"type":"general","prompt":"work"}`, plan: true, reads: true},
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
			if tc.plan {
				child.PlanMode = database.NullChatPlanMode{ChatPlanMode: database.ChatPlanModePlan, Valid: true}
			}

			o := turn(child)
			o.d.Classify = forkCLIClassifyTool
			snap, err := o.d.snapshot()
			require.NoError(t, err)
			listed := forkCLITestListed(t, snap, forkCLIShellDetached)
			read := o.call(ctx, t, "call_read", "coder tool read_memory --name release-owner")
			if tc.reads {
				require.Contains(t, listed, chattool.ReadMemoryToolName)
				require.Equal(t, "Ask Alice.", forkCLIResultJSON(t, read)["body"])
			} else {
				require.NotContains(t, listed, chattool.ReadMemoryToolName)
				require.Equal(t, forkclitool.ErrorUnknownTool, read.Result.Error.Code)
			}
			bodies := func() map[string]string {
				rows, err := f.db.GetChatProjectMemoriesByProjectID(ctx, project.ID)
				require.NoError(t, err)
				out := make(map[string]string, len(rows))
				for _, row := range rows {
					out[row.ChatProjectMemory.Name] = row.ChatProjectMemory.Body
				}
				return out
			}
			steps := []struct {
				name, input string
				want        map[string]string
			}{
				{chattool.SaveMemoryToolName, `{"name":"deploy-day","description":"d","body":"Monday"}`, map[string]string{"release-owner": "Ask Alice.", "deploy-day": "Monday"}},
				{chattool.EditMemoryToolName, `{"name":"deploy-day","edits":[{"search":"Mon","replace":"Tues"}]}`, map[string]string{"release-owner": "Ask Alice.", "deploy-day": "Tuesday"}},
				{chattool.ConsolidateMemoryToolName, `{"delete":["deploy-day"],"save":[{"name":"deploy","description":"d","body":"Friday"}]}`, map[string]string{"release-owner": "Ask Alice.", "deploy": "Friday"}},
				{chattool.DeleteMemoryToolName, `{"name":"deploy"}`, map[string]string{"release-owner": "Ask Alice."}},
			}
			for _, step := range steps {
				before := bodies()
				// A script never changes memory, whatever the child may do.
				grant, err := o.d.mintGrant(time.Now().Add(time.Hour))
				require.NoError(t, err)
				script := o.d.Dispatch(ctx, grant, forkCLIInvocation{RequestID: uuid.New(), ToolID: "builtin:" + step.name, Input: []byte(step.input)})
				code := forkclitool.ErrorUnknownTool
				if tc.writes {
					code = forkclitool.ErrorStandalone
				}
				requireForkCLIError(t, script, forkclitool.CallError, code)
				require.Equal(t, before, bodies(), step.name)

				out := o.call(ctx, t, "call_"+step.name, "coder tool "+step.name+" --json '"+step.input+"'")
				if tc.writes {
					require.Contains(t, listed, step.name)
					forkCLIResultJSON(t, out)
					require.Equal(t, step.want, bodies(), step.name)
					continue
				}
				require.NotContains(t, listed, step.name)
				require.NotNil(t, out.Result.Error, step.name)
				require.Equal(t, forkclitool.ErrorUnknownTool, out.Result.Error.Code, step.name)
				require.Equal(t, before, bodies(), step.name)
			}
		})
	}
}
