package chatd

import (
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// TestForkCLIControlStepReadTemplate runs the read_template bootstrap
// through bash in a chat with no workspace. The model sees what the tool
// returned, for a template that exists and for one that does not, so the
// bash call never answers with a result the tool did not give.
func TestForkCLIControlStepReadTemplate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		seed bool
		want string
	}{
		{name: "Found", seed: true, want: "shell-step-template"},
		{name: "NotFound", want: "template not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			templateID := uuid.New()
			f := newForkCLIParkFixture(t, forkCLIParkOptions{
				authz:   true,
				control: forkCLIControlScope(),
				steps: [][]chattest.AnthropicChunk{
					forkCLIBashStep(t, "coder tool "+forkCLIReadTemplate+" --template_id "+templateID.String()),
				},
				seed: func(db database.Store, org database.Organization, _ database.ChatModelConfig) {
					if !tc.seed {
						return
					}
					author := dbgen.User(t, db, database.User{})
					versionID := uuid.New()
					dbgen.Template(t, db, database.Template{
						ID:              templateID,
						Name:            "shell-step-template",
						OrganizationID:  org.ID,
						CreatedBy:       author.ID,
						ActiveVersionID: versionID,
						AgentsAllowed:   true,
					})
					dbgen.TemplateVersion(t, db, database.TemplateVersion{
						ID:             versionID,
						TemplateID:     uuid.NullUUID{UUID: templateID, Valid: true},
						OrganizationID: org.ID,
						CreatedBy:      author.ID,
					})
				},
			})
			f.wait(t, database.ChatStatusWaiting)
			streams := f.streams()
			require.Len(t, streams, 2)
			text := promptLoadRequestText(t, streams[1])
			require.Contains(t, text, tc.want)
			require.Equal(t, []string{
				forkCLIToolEvent(agenthooks.EventPreToolUse, chattool.ExecuteToolName),
				forkCLIToolEvent(agenthooks.EventPreToolUse, forkCLIReadTemplate),
				forkCLIToolEvent(agenthooks.EventPostToolUse, forkCLIReadTemplate),
				forkCLIToolEvent(agenthooks.EventPostToolUse, chattool.ExecuteToolName),
			}, f.toolEvents())
			require.Len(t, f.toolParts(t, codersdk.ChatMessagePartTypeToolResult), 1)
			rows := f.controlRows(t)
			require.Len(t, rows, 1)
			require.Equal(t, "builtin:"+forkCLIReadTemplate, rows[0].ToolID)
			require.Equal(t, string(forkclitool.EventCompleted), rows[0].State)
		})
	}
}

// TestForkCLIControlStepArchive archives the chat while the bound tool's
// pre hook runs. The archive interrupts the turn first, which cancels the
// hook, so the tool never runs, the bash call gets the interrupt's result,
// no model step follows, and the chat ends archived.
func TestForkCLIControlStepArchive(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	release := make(chan struct{})
	var once atomic.Bool
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control:     forkCLIControlScope(),
		experiments: codersdk.Experiments{codersdk.ExperimentForkNestedSubagents},
		steps:       [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIControlCommand)},
		respondAll: func(event forkCLIHookEvent) (int, string) {
			if event.Type == agenthooks.EventPreToolUse && event.ToolName == forkCLIListTemplates && once.CompareAndSwap(false, true) {
				close(started)
				<-release
			}
			return http.StatusOK, "{}"
		},
	})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	select {
	case <-started:
	case <-f.ctx.Done():
		t.Fatal("the list_templates pre hook never ran")
	}
	chat, err := f.store.db.GetChatByID(f.ctx, f.chat.ID)
	require.NoError(t, err)
	require.NoError(t, f.server.ArchiveChat(f.ctx, chat))

	chat, err = f.store.db.GetChatByID(f.ctx, f.chat.ID)
	require.NoError(t, err)
	require.True(t, chat.Archived)
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 1)
	require.Contains(t, string(results[0].Result), interruptedToolResultErrorMessage)
	require.NotContains(t, f.toolEvents(), forkCLIToolEvent(agenthooks.EventPostToolUse, forkCLIListTemplates))
	require.Len(t, f.streams(), 1)
}
