//go:build linux

package chatd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/toolsdk/workspacetools"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
)

// forkCLIImageConn is an agent connection whose files are all png.
type forkCLIImageConn struct {
	*forkCLIParityConn
	png []byte
}

func (c forkCLIImageConn) ReadFile(_ context.Context, path string, _, _ int64) (io.ReadCloser, string, error) {
	c.record("read " + path)
	return io.NopCloser(bytes.NewReader(c.png)), "image/png", nil
}

var _ workspacesdk.AgentConn = forkCLIImageConn{}

// forkCLILiteralImageResult is the stored media result of a bash call: the
// image and the execute result in its text.
type forkCLILiteralImageResult struct {
	Data     []byte `json:"data"`
	MimeType string `json:"mime_type"`
	Text     string `json:"text"`
}

// TestForkCLILiteralStepImage runs `coder tool view_image` as a whole bash
// call. The bash result is a media result: the model sees the image in it
// on the next request, and the stored part holds the image and the
// execute result. The journal keeps only the notice.
func TestForkCLILiteralStepImage(t *testing.T) {
	t.Parallel()
	png := testPNG(t, 8, 8)
	conn := forkCLIImageConn{forkCLIParityConn: &forkCLIParityConn{}, png: png}
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		conn:        conn,
		ready:       true,
		control:     forkCLIControlScope(),
		experiments: codersdk.Experiments{codersdk.ExperimentForkViewImage},
		steps:       [][]chattest.AnthropicChunk{forkCLIBashStep(t, "coder tool view_image --path /tmp/a.png")},
	})
	f.wait(t, database.ChatStatusWaiting)

	parts := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, parts, 1)
	require.Equal(t, forkCLIBashToolName, parts[0].ToolName)
	require.True(t, parts[0].IsMedia, string(parts[0].Result))
	var stored forkCLILiteralImageResult
	require.NoError(t, json.Unmarshal(parts[0].Result, &stored))
	require.Equal(t, png, stored.Data)
	require.Equal(t, "image/png", stored.MimeType)
	var execute workspacetools.ExecuteResult
	require.NoError(t, json.Unmarshal([]byte(stored.Text), &execute), stored.Text)
	require.Contains(t, stored.Text, "the tool returned image/png media, which is shown to you")
	require.Equal(t, []string{"read /tmp/a.png"}, conn.recorded())

	streams := f.streams()
	require.Len(t, streams, 2)
	images, texts := forkModelMediaImages(t, streams[1])
	require.Equal(t, []string{base64.StdEncoding.EncodeToString(png)}, images)
	require.Equal(t, []string{stored.Text}, texts)

	rows := f.controlRows(t)
	require.Len(t, rows, 1)
	require.Equal(t, "builtin:"+viewImageToolName, rows[0].ToolID)
	require.Contains(t, string(rows[0].Result.RawMessage), forkCLIScriptMediaNotice("image/png"))
	require.NotContains(t, string(rows[0].Result.RawMessage), base64.StdEncoding.EncodeToString(png))
}

// TestForkCLIE2ELiteralImage runs view_image on a real agent. As a whole
// bash call the next model request shows the image in the bash result, and
// so does the request of the next turn. In a script the call gets only the
// notice, and no request shows the image.
func TestForkCLIE2ELiteralImage(t *testing.T) {
	t.Parallel()
	for name, script := range map[string]bool{"Literal": false, "Script": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			png := testPNG(t, 8, 8)
			encoded := base64.StdEncoding.EncodeToString(png)
			path := filepath.Join(t.TempDir(), "plot.png")
			require.NoError(t, os.WriteFile(path, png, 0o600))
			command := "coder tool view_image --path " + forkCLIE2EQuote(path)
			if script {
				command = fmt.Sprintf("%s; echo rc=$?", forkCLIE2EClient(t, "view_image", "--path", path))
			}
			f := newForkCLIE2E(t, forkCLIE2EOptions{
				chatOrg:     true,
				control:     true,
				experiments: codersdk.Experiments{codersdk.ExperimentForkViewImage},
				steps:       [][]chattest.AnthropicChunk{forkCLIBashStep(t, command)},
			})
			f.wait(t, database.ChatStatusWaiting)

			results := f.results(t)
			require.Len(t, results, 1)
			require.Equal(t, forkCLIBashToolName, results[0].ToolName)
			streams := f.streams()
			require.Len(t, streams, 2)
			images, texts := forkModelMediaImages(t, streams[1])
			if script {
				require.False(t, results[0].IsMedia)
				require.Contains(t, string(results[0].Result), "which scripts do not receive. Run the tool as a whole bash call to see it.")
				require.Contains(t, string(results[0].Result), "rc=0")
				require.Empty(t, images)
				bashImages, _ := forkBashMediaImages(t, streams[1])
				require.Empty(t, bashImages)
				return
			}
			require.True(t, results[0].IsMedia, string(results[0].Result))
			require.Equal(t, []string{encoded}, images)
			require.Len(t, texts, 1)
			require.Contains(t, texts[0], "which is shown to you")

			_, err := f.server.SendMessage(f.ctx, SendMessageOptions{
				ChatID:       f.chat.ID,
				CreatedBy:    f.chat.OwnerID,
				Content:      []codersdk.ChatMessagePart{codersdk.ChatMessageText("next")},
				BusyBehavior: SendMessageBusyBehaviorQueue,
			})
			require.NoError(t, err)
			testutil.Eventually(f.ctx, t, func(context.Context) bool { return len(f.streams()) == 3 }, testutil.IntervalFast)
			f.wait(t, database.ChatStatusWaiting)
			rebuilt, rebuiltTexts := forkModelMediaImages(t, f.streams()[2])
			require.Equal(t, images, rebuilt, "the rebuilt prompt shows the same image")
			require.Equal(t, texts, rebuiltTexts)
			require.False(t, strings.Contains(texts[0], encoded), "the text holds no image")
		})
	}
}
