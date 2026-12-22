//go:build linux

package chatd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// forkModelMediaImages returns the image data of every tool result of an
// Anthropic request, with the text of the same results.
func forkModelMediaImages(t *testing.T, req chattest.AnthropicRequest) (images, texts []string) {
	t.Helper()
	type block struct {
		Type    string          `json:"type"`
		Text    string          `json:"text"`
		Content json.RawMessage `json:"content"`
		Source  struct {
			MediaType string `json:"media_type"`
			Data      string `json:"data"`
		} `json:"source"`
	}
	for _, message := range req.Messages {
		var blocks []block
		if json.Unmarshal(message.Content, &blocks) != nil {
			continue
		}
		for _, result := range blocks {
			var inner []block
			if result.Type != "tool_result" || json.Unmarshal(result.Content, &inner) != nil {
				continue
			}
			for _, part := range inner {
				switch part.Type {
				case "image":
					require.Equal(t, "image/png", part.Source.MediaType)
					images = append(images, part.Source.Data)
				case "text":
					texts = append(texts, part.Text)
				}
			}
		}
	}
	return images, texts
}

// TestForkCLIE2EModelMedia attaches an image on a CLI turn. The next model
// request shows the image in the tool result, and so does the request of
// the next turn, which builds the prompt again from the rows.
func TestForkCLIE2EModelMedia(t *testing.T) {
	t.Parallel()
	png := testPNG(t, 8, 8)
	path := filepath.Join(t.TempDir(), "shot.png")
	require.NoError(t, os.WriteFile(path, png, 0o600))

	f := newForkCLIE2E(t, forkCLIE2EOptions{chatOrg: true, steps: [][]chattest.AnthropicChunk{
		chattest.AnthropicToolCallChunks(forkAttachFileToolName, `{"path":"`+path+`"}`),
	}})
	f.wait(t, database.ChatStatusWaiting)

	want := []string{base64.StdEncoding.EncodeToString(png)}
	streams := f.streams()
	require.Len(t, streams, 2)
	images, texts := forkModelMediaImages(t, streams[1])
	require.Equal(t, want, images)
	require.Len(t, texts, 1)
	_, marked := forkMarkedAttachment(texts[0])
	require.True(t, marked, "the result text carries the marker")

	results := f.results(t)
	require.Len(t, results, 1)
	require.Equal(t, forkAttachFileToolName, results[0].ToolName)
	_, marked = forkMarkedAttachment(string(results[0].Result))
	require.True(t, marked, "the stored result carries the marker")

	_, err := f.server.SendMessage(f.ctx, SendMessageOptions{
		ChatID:       f.chat.ID,
		CreatedBy:    f.chat.OwnerID,
		Content:      []codersdk.ChatMessagePart{codersdk.ChatMessageText("next")},
		BusyBehavior: SendMessageBusyBehaviorQueue,
	})
	require.NoError(t, err)
	testutil.Eventually(f.ctx, t, func(context.Context) bool { return len(f.streams()) == 3 }, testutil.IntervalFast)
	f.wait(t, database.ChatStatusWaiting)

	images, rebuilt := forkModelMediaImages(t, f.streams()[2])
	require.Equal(t, want, images, "the rebuilt prompt shows the same image")
	require.Equal(t, texts, rebuilt)
}

// forkSeedWorkspaceBindingInOrg is seedWorkspaceBinding with the workspace
// in the organization orgID.
func forkSeedWorkspaceBindingInOrg(
	t *testing.T,
	db database.Store,
	userID, orgID uuid.UUID,
) (database.WorkspaceTable, database.WorkspaceBuild, database.WorkspaceAgent) {
	t.Helper()
	tv := dbgen.TemplateVersion(t, db, database.TemplateVersion{OrganizationID: orgID, CreatedBy: userID})
	tpl := dbgen.Template(t, db, database.Template{CreatedBy: userID, OrganizationID: orgID, ActiveVersionID: tv.ID})
	workspace := dbgen.Workspace(t, db, database.WorkspaceTable{TemplateID: tpl.ID, OwnerID: userID, OrganizationID: orgID})
	job := dbgen.ProvisionerJob(t, db, nil, database.ProvisionerJob{InitiatorID: userID, OrganizationID: orgID})
	build := dbgen.WorkspaceBuild(t, db, database.WorkspaceBuild{TemplateVersionID: tv.ID, WorkspaceID: workspace.ID, JobID: job.ID})
	resource := dbgen.WorkspaceResource(t, db, database.WorkspaceResource{Transition: database.WorkspaceTransitionStart, JobID: job.ID})
	agent := dbgen.WorkspaceAgent(t, db, database.WorkspaceAgent{ResourceID: resource.ID, Name: "main"})
	return workspace, build, agent
}
