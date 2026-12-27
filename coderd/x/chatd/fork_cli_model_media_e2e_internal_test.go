//go:build linux

package chatd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
	tpl := dbgen.Template(t, db, database.Template{CreatedBy: userID, OrganizationID: orgID, ActiveVersionID: tv.ID, AgentsAllowed: true})
	workspace := dbgen.Workspace(t, db, database.WorkspaceTable{TemplateID: tpl.ID, OwnerID: userID, OrganizationID: orgID})
	job := dbgen.ProvisionerJob(t, db, nil, database.ProvisionerJob{InitiatorID: userID, OrganizationID: orgID})
	build := dbgen.WorkspaceBuild(t, db, database.WorkspaceBuild{TemplateVersionID: tv.ID, WorkspaceID: workspace.ID, JobID: job.ID})
	resource := dbgen.WorkspaceResource(t, db, database.WorkspaceResource{Transition: database.WorkspaceTransitionStart, JobID: job.ID})
	agent := dbgen.WorkspaceAgent(t, db, database.WorkspaceAgent{ResourceID: resource.ID, Name: "main"})
	return workspace, build, agent
}

// forkBashMediaImages returns the image data of every user message block
// of an Anthropic request that is not inside a tool result, with the text
// blocks of the same messages.
func forkBashMediaImages(t *testing.T, req chattest.AnthropicRequest) (images, texts []string) {
	t.Helper()
	type block struct {
		Type   string `json:"type"`
		Text   string `json:"text"`
		Source struct {
			MediaType string `json:"media_type"`
			Data      string `json:"data"`
		} `json:"source"`
	}
	for _, message := range req.Messages {
		var blocks []block
		if message.Role != "user" || json.Unmarshal(message.Content, &blocks) != nil {
			continue
		}
		for _, part := range blocks {
			switch part.Type {
			case "image":
				require.Equal(t, "image/png", part.Source.MediaType)
				images = append(images, part.Source.Data)
			case "text":
				texts = append(texts, part.Text)
			}
		}
	}
	return images, texts
}

// TestForkCLIE2EBashAttach runs a script on a real agent that renders an
// image and attaches it with `coder tool attach_file`. The next model
// request shows the image after the bash result, and so does the request
// of the next turn. With --no-attach the file is saved and no request
// shows it.
func TestForkCLIE2EBashAttach(t *testing.T) {
	t.Parallel()
	for name, noAttach := range map[string]bool{"Attach": false, "NoAttach": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			png := testPNG(t, 8, 8)
			encoded := base64.StdEncoding.EncodeToString(png)
			path := filepath.Join(t.TempDir(), "plot.png")
			args := []string{"attach_file", "--path", path}
			if noAttach {
				args = append(args, "--no-attach")
			}
			command := fmt.Sprintf("printf %%s %s | base64 -d > %s && %s; echo rc=$?",
				forkCLIE2EQuote(encoded), forkCLIE2EQuote(path), forkCLIE2EClient(t, args...))
			f := newForkCLIE2E(t, forkCLIE2EOptions{chatOrg: true, steps: [][]chattest.AnthropicChunk{forkCLIBashStep(t, command)}})
			f.wait(t, database.ChatStatusWaiting)

			var result forkCLIBashResult
			var callID string
			for _, part := range f.results(t) {
				if part.ToolName == forkCLIBashToolName {
					callID = part.ToolCallID
					require.NoError(t, json.Unmarshal(part.Result, &result), string(part.Result))
				}
			}
			require.Contains(t, result.Output, "rc=0")
			require.Len(t, result.Attachments, 1)
			ref := result.Attachments[0]
			require.Equal(t, "plot.png", ref.Name)
			require.NotNil(t, ref.FileID)
			require.Equal(t, !noAttach, ref.ModelMedia)

			streams := f.streams()
			require.Len(t, streams, 2)
			images, texts := forkBashMediaImages(t, streams[1])
			if noAttach {
				require.Empty(t, images)
				return
			}
			require.Equal(t, []string{encoded}, images)
			require.Contains(t, strings.Join(texts, "\n"), callID)
			require.Contains(t, strings.Join(texts, "\n"), "Added by Coder, not by the user.")
			nested, _ := forkModelMediaImages(t, streams[1])
			require.Empty(t, nested, "the image is not inside the tool result")

			_, err := f.server.SendMessage(f.ctx, SendMessageOptions{
				ChatID:       f.chat.ID,
				CreatedBy:    f.chat.OwnerID,
				Content:      []codersdk.ChatMessagePart{codersdk.ChatMessageText("next")},
				BusyBehavior: SendMessageBusyBehaviorQueue,
			})
			require.NoError(t, err)
			testutil.Eventually(f.ctx, t, func(context.Context) bool { return len(f.streams()) == 3 }, testutil.IntervalFast)
			f.wait(t, database.ChatStatusWaiting)
			rebuilt, _ := forkBashMediaImages(t, f.streams()[2])
			require.Equal(t, images, rebuilt, "the rebuilt prompt shows the same image")
		})
	}
}

// TestForkCLIE2EBashAttachCap runs a script on a real agent that attaches
// one file more than one bash call may store. The last call fails, stores
// no file, and the bash result names every stored file.
func TestForkCLIE2EBashAttachCap(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	commands := make([]string, 0, forkCLIBashMaxFiles+1)
	for i := range forkCLIBashMaxFiles + 1 {
		path := filepath.Join(dir, fmt.Sprintf("note%d.txt", i))
		commands = append(commands, fmt.Sprintf("printf note > %s && %s; echo rc%d=$?",
			forkCLIE2EQuote(path), forkCLIE2EClient(t, "attach_file", "--no-attach", "--path", path), i))
	}
	f := newForkCLIE2E(t, forkCLIE2EOptions{chatOrg: true, steps: [][]chattest.AnthropicChunk{
		forkCLIBashStep(t, strings.Join(commands, "; ")),
	}})
	f.wait(t, database.ChatStatusWaiting)

	var result forkCLIBashResult
	for _, part := range f.results(t) {
		if part.ToolName == forkCLIBashToolName {
			require.NoError(t, json.Unmarshal(part.Result, &result), string(part.Result))
		}
	}
	for i := range forkCLIBashMaxFiles {
		require.Contains(t, result.Output, fmt.Sprintf("rc%d=0", i))
	}
	require.NotContains(t, result.Output, fmt.Sprintf("rc%d=0", forkCLIBashMaxFiles))
	require.Contains(t, result.Output, "one bash call stores at most")
	require.Len(t, result.Attachments, forkCLIBashMaxFiles)

	files, err := f.db.GetChatFileMetadataByChatID(f.ctx, f.chat.ID)
	require.NoError(t, err)
	require.Len(t, files, forkCLIBashMaxFiles, "the refused call stores no file")
}
