package chatd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
)

// forkModelMediaStore records the file loads of forkResultMedia and can
// fail its queries.
type forkModelMediaStore struct {
	database.Store
	mu          sync.Mutex
	loads       [][]uuid.UUID
	metadataErr error
	filesErr    error
}

func (s *forkModelMediaStore) GetChatFileMetadataByChatID(ctx context.Context, chatID uuid.UUID) ([]database.GetChatFileMetadataByChatIDRow, error) {
	if s.metadataErr != nil {
		return nil, s.metadataErr
	}
	return s.Store.GetChatFileMetadataByChatID(ctx, chatID)
}

func (s *forkModelMediaStore) GetChatFilesByIDs(ctx context.Context, ids []uuid.UUID) ([]database.ChatFile, error) {
	s.mu.Lock()
	s.loads = append(s.loads, slices.Clone(ids))
	s.mu.Unlock()
	if s.filesErr != nil {
		return nil, s.filesErr
	}
	return s.Store.GetChatFilesByIDs(ctx, ids)
}

type forkModelMediaFixture struct {
	db    database.Store
	store *forkModelMediaStore
	srv   *Server
	chat  database.Chat
}

func newForkModelMediaFixture(t *testing.T) *forkModelMediaFixture {
	t.Helper()
	db, _ := dbtestutil.NewDB(t)
	user, org, model := seedInternalChatDeps(t, db)
	chat := dbgen.Chat(t, db, database.Chat{OwnerID: user.ID, OrganizationID: org.ID, LastModelConfigID: model.ID})
	store := &forkModelMediaStore{Store: db}
	return &forkModelMediaFixture{db: db, store: store, srv: &Server{db: store}, chat: chat}
}

// file stores a file of the chat's owner and organization and links it
// to the chat.
func (f *forkModelMediaFixture) file(t *testing.T, mediaType string, data []byte) uuid.UUID {
	t.Helper()
	return insertLinkedChatFile(chatdTestContext(t), t, f.db, f.chat.ID, f.chat.OwnerID, f.chat.OrganizationID, "file", mediaType, data)
}

func (f *forkModelMediaFixture) run(t *testing.T, rows []database.ChatMessage, prompt []fantasy.Message) []fantasy.Message {
	t.Helper()
	logger := slogtest.Make(t, &slogtest.Options{IgnoreErrors: true})
	return f.srv.forkResultMedia(chatdTestContext(t), logger, f.chat, rows, prompt, routedModel("anthropic", "anthropic"))
}

// forkModelMediaRow is an assistant row with a file part for each ID.
func forkModelMediaRow(t *testing.T, visibility database.ChatMessageVisibility, ids ...uuid.UUID) database.ChatMessage {
	t.Helper()
	var parts []codersdk.ChatMessagePart
	for _, id := range ids {
		parts = append(parts, codersdk.ChatMessageFile(id, "image/png", "file"))
	}
	content, err := chatprompt.MarshalParts(parts)
	require.NoError(t, err)
	return database.ChatMessage{
		Role:           database.ChatMessageRoleAssistant,
		Visibility:     visibility,
		Content:        content,
		ContentVersion: chatprompt.ContentVersionV1,
	}
}

// forkModelMediaResult is the text of a marked attach_file result for id.
func forkModelMediaResult(id uuid.UUID) string {
	return fmt.Sprintf(`{"file_id":%q,"model_media":true,"name":"file","ok":true}`, id)
}

// forkModelMediaTurn is a call of tool and its text result.
func forkModelMediaTurn(id, tool, text string) []fantasy.Message {
	return []fantasy.Message{
		{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.ToolCallPart{ToolCallID: id, ToolName: tool}}},
		{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{fantasy.ToolResultPart{ToolCallID: id, Output: fantasy.ToolResultOutputContentText{Text: text}}}},
	}
}

func forkModelMediaOutput(msg fantasy.Message) fantasy.ToolResultOutputContent {
	return msg.Content[0].(fantasy.ToolResultPart).Output
}

func TestForkResultMedia(t *testing.T) {
	t.Parallel()

	png := testPNG(t, 4, 4)

	t.Run("Delivers", func(t *testing.T) {
		t.Parallel()
		f := newForkModelMediaFixture(t)
		id := f.file(t, "image/png", png)
		text := forkModelMediaResult(id)
		prompt := forkModelMediaTurn("a", forkAttachFileToolName, text)
		before, err := json.Marshal(prompt)
		require.NoError(t, err)

		out := f.run(t, []database.ChatMessage{forkModelMediaRow(t, database.ChatMessageVisibilityBoth, id)}, prompt)
		require.Equal(t, fantasy.ToolResultOutputContentMedia{
			Data:      base64.StdEncoding.EncodeToString(png),
			MediaType: "image/png",
			Text:      text,
			Filename:  "file",
		}, forkModelMediaOutput(out[1]))
		require.Equal(t, [][]uuid.UUID{{id}}, f.store.loads)

		after, err := json.Marshal(prompt)
		require.NoError(t, err)
		require.JSONEq(t, string(before), string(after), "the input is unchanged")
	})

	// A result that is not a marked attach_file result is left as is, and
	// no file is read.
	t.Run("Unmarked", func(t *testing.T) {
		t.Parallel()
		f := newForkModelMediaFixture(t)
		id := f.file(t, "image/png", png)
		rows := []database.ChatMessage{forkModelMediaRow(t, database.ChatMessageVisibilityBoth, id)}
		for name, prompt := range map[string][]fantasy.Message{
			"NoMarker":  forkModelMediaTurn("a", forkAttachFileToolName, fmt.Sprintf(`{"file_id":%q,"name":"file","ok":true}`, id)),
			"OtherTool": forkModelMediaTurn("a", "read_file", forkModelMediaResult(id)),
			"Failed":    forkModelMediaTurn("a", forkAttachFileToolName, fmt.Sprintf(`{"ok":false,"file_id":%q,"model_media":true}`, id)),
			"NotJSON":   forkModelMediaTurn("a", forkAttachFileToolName, "model_media"),
		} {
			out := f.run(t, rows, prompt)
			require.Same(t, &prompt[0], &out[0], name)
		}
		require.Empty(t, f.store.loads)
	})

	t.Run("NotShown", func(t *testing.T) {
		t.Parallel()
		f := newForkModelMediaFixture(t)
		ctx := chatdTestContext(t)
		other := dbgen.User(t, f.db, database.User{})
		otherOrg := dbgen.Organization(t, f.db, database.Organization{})
		insert := func(owner, org uuid.UUID, link bool) uuid.UUID {
			file, err := f.db.InsertChatFile(ctx, database.InsertChatFileParams{
				OwnerID: owner, OrganizationID: org, Name: "file", Mimetype: "image/png", Data: png,
			})
			require.NoError(t, err)
			if link {
				_, err = f.db.LinkChatFiles(ctx, database.LinkChatFilesParams{
					ChatID: f.chat.ID, MaxFileLinks: int32(codersdk.DefaultChatMaxAttachmentsPerChat), FileIds: []uuid.UUID{file.ID},
				})
				require.NoError(t, err)
			}
			return file.ID
		}
		imageLimit, _ := viewImageSizeLimit(routedModel("anthropic", "anthropic"))

		notAssistant := f.file(t, "image/png", png)
		hidden := f.file(t, "image/png", png)
		cases := []struct {
			name string
			id   uuid.UUID
			row  bool
			note string
		}{
			{"NotAnAttachment", notAssistant, false, "[file not shown: it is not an attachment of this chat.]"},
			{"HiddenRow", hidden, false, "[file not shown: it is not an attachment of this chat.]"},
			{"Unlinked", insert(f.chat.OwnerID, f.chat.OrganizationID, false), true, "[file not shown: the attached file no longer exists.]"},
			{"Missing", uuid.New(), true, "[file not shown: the attached file no longer exists.]"},
			{"OtherOwner", insert(other.ID, f.chat.OrganizationID, true), true, "[file not shown: it is not an attachment of this chat.]"},
			{"OtherOrganization", insert(f.chat.OwnerID, otherOrg.ID, true), true, "[file not shown: it is not an attachment of this chat.]"},
			{"TypeRefused", f.file(t, "application/zip", []byte("PK\x03\x04")), true, "[file not shown: this model does not accept application/zip files.]"},
			{"TooLarge", f.file(t, "image/png", make([]byte, imageLimit+1)), true, fmt.Sprintf(
				"[file not shown: %d bytes is larger than the limit of %d bytes for this model.]", imageLimit+1, imageLimit)},
		}
		rows := []database.ChatMessage{forkModelMediaRow(t, database.ChatMessageVisibilityUser, hidden)}
		var prompt []fantasy.Message
		for _, c := range cases {
			if c.row {
				rows = append(rows, forkModelMediaRow(t, database.ChatMessageVisibilityBoth, c.id))
			}
			prompt = append(prompt, forkModelMediaTurn(c.name, forkAttachFileToolName, forkModelMediaResult(c.id))...)
		}

		out := f.run(t, rows, prompt)
		for i, c := range cases {
			require.Equal(t, fantasy.ToolResultOutputContentText{Text: c.note + "\n\n" + forkModelMediaResult(c.id)},
				forkModelMediaOutput(out[2*i+1]), c.name)
		}
		require.Empty(t, f.store.loads, "no bytes are read for a file that is not shown")
	})

	// The newest files are kept, and only their bytes are read.
	t.Run("Budget", func(t *testing.T) {
		t.Parallel()
		for name, c := range map[string]struct {
			count     int
			mediaType string
			size      int
		}{
			"Count": {maxViewedImagesInPrompt + 2, "image/png", 0},
			"Bytes": {3, "text/plain", maxViewedImageBytesInPrompt/2 + 1},
		} {
			f := newForkModelMediaFixture(t)
			var ids []uuid.UUID
			var prompt []fantasy.Message
			for i := range c.count {
				data := png
				if c.size > 0 {
					data = bytes.Repeat([]byte{'a' + byte(i)}, c.size)
				}
				id := f.file(t, c.mediaType, data)
				ids = append(ids, id)
				prompt = append(prompt, forkModelMediaTurn(fmt.Sprint(i), forkAttachFileToolName, forkModelMediaResult(id))...)
			}
			out := f.run(t, []database.ChatMessage{forkModelMediaRow(t, database.ChatMessageVisibilityBoth, ids...)}, prompt)
			dropped := 2
			for i, id := range ids {
				output := forkModelMediaOutput(out[2*i+1])
				if i < dropped {
					require.Equal(t, fantasy.ToolResultOutputContentText{Text: forkAttachedFileDroppedNote + "\n\n" + forkModelMediaResult(id)}, output, "%s: file %d", name, i)
					continue
				}
				_, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](output)
				require.True(t, ok, "%s: file %d is kept", name, i)
			}
			require.Len(t, f.store.loads, 1, name)
			require.ElementsMatch(t, ids[dropped:], f.store.loads[0], name)
		}
	})

	// Two results of the same file both get it, and it is read once.
	t.Run("SameFileTwice", func(t *testing.T) {
		t.Parallel()
		f := newForkModelMediaFixture(t)
		id := f.file(t, "image/png", png)
		prompt := slices.Concat(
			forkModelMediaTurn("a", forkAttachFileToolName, forkModelMediaResult(id)),
			forkModelMediaTurn("b", forkAttachFileToolName, forkModelMediaResult(id)),
		)
		out := f.run(t, []database.ChatMessage{forkModelMediaRow(t, database.ChatMessageVisibilityBoth, id)}, prompt)
		for _, i := range []int{1, 3} {
			_, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](forkModelMediaOutput(out[i]))
			require.True(t, ok)
		}
		require.Equal(t, [][]uuid.UUID{{id}}, f.store.loads)
	})

	t.Run("QueryError", func(t *testing.T) {
		t.Parallel()
		for name, fail := range map[string]func(*forkModelMediaStore){
			"Metadata": func(s *forkModelMediaStore) { s.metadataErr = xerrors.New("boom") },
			"Files":    func(s *forkModelMediaStore) { s.filesErr = xerrors.New("boom") },
		} {
			f := newForkModelMediaFixture(t)
			id := f.file(t, "image/png", png)
			fail(f.store)
			prompt := forkModelMediaTurn("a", forkAttachFileToolName, forkModelMediaResult(id))
			out := f.run(t, []database.ChatMessage{forkModelMediaRow(t, database.ChatMessageVisibilityBoth, id)}, prompt)
			require.Same(t, &prompt[0], &out[0], name)
		}
	})

	// An image the provider would reject, as view_image rejects it, stays
	// text, so it cannot fail every later request.
	t.Run("Unsendable", func(t *testing.T) {
		t.Parallel()
		f := newForkModelMediaFixture(t)
		cases := []struct {
			name string
			id   uuid.UUID
			note string
		}{
			{"TooWide", f.file(t, "image/png", testPNG(t, viewImageMaxDimension+1, 1)), fmt.Sprintf(
				"[file not shown: it is %dx1 pixels, and images are shown with at most %d pixels per side and %d pixels in total.]",
				viewImageMaxDimension+1, viewImageMaxDimension, viewImageMaxPixels)},
			{"Truncated", f.file(t, "image/png", png[:len(png)-4]), "[file not shown: it is not a valid image/png image: truncated before the IEND chunk.]"},
			{"Animated", f.file(t, "image/webp", testWebPANMF(9, 10)), "[file not shown: it is an animated image/webp image, and only still images are shown.]"},
		}
		var rows []database.ChatMessage
		var prompt []fantasy.Message
		for _, c := range cases {
			rows = append(rows, forkModelMediaRow(t, database.ChatMessageVisibilityBoth, c.id))
			prompt = append(prompt, forkModelMediaTurn(c.name, forkAttachFileToolName, forkModelMediaResult(c.id))...)
		}
		out := f.run(t, rows, prompt)
		for i, c := range cases {
			require.Equal(t, fantasy.ToolResultOutputContentText{Text: c.note + "\n\n" + forkModelMediaResult(c.id)},
				forkModelMediaOutput(out[2*i+1]), c.name)
		}
	})
}

func TestForkModelMediaTool(t *testing.T) {
	t.Parallel()

	attach := func(resp fantasy.ToolResponse, err error) forkCLIFakeTool {
		tool := newForkCLITestTool(forkAttachFileToolName)
		tool.description = "Attach a file."
		tool.run = func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) { return resp, err }
		return tool
	}

	t.Run("Marks", func(t *testing.T) {
		t.Parallel()
		resp := fantasy.NewTextResponse(`{"ok":true,"file_id":"f"}`)
		resp.Metadata = "attachments"
		tool := forkModelMediaTool{AgentTool: attach(resp, nil)}
		require.Equal(t, "Attach a file."+forkModelMediaDescription, tool.Info().Description)

		got, err := tool.Run(context.Background(), fantasy.ToolCall{})
		require.NoError(t, err)
		require.JSONEq(t, `{"ok":true,"file_id":"f","model_media":true}`, got.Content)
		require.Equal(t, "attachments", got.Metadata)
		id, ok := forkMarkedAttachment(got.Content)
		require.False(t, ok, "f is not a file ID")
		require.Equal(t, uuid.Nil, id)
	})

	t.Run("LeavesOthers", func(t *testing.T) {
		t.Parallel()
		image := fantasy.NewImageResponse([]byte("x"), "image/png")
		image.Content = `{"ok":true}`
		for name, resp := range map[string]fantasy.ToolResponse{
			"Error":   fantasy.NewTextErrorResponse(`{"ok":true}`),
			"NotOK":   fantasy.NewTextResponse(`{"ok":false}`),
			"NotJSON": fantasy.NewTextResponse("attached"),
			"Image":   image,
		} {
			got, err := forkModelMediaTool{AgentTool: attach(resp, nil)}.Run(context.Background(), fantasy.ToolCall{})
			require.NoError(t, err)
			require.Equal(t, resp, got, name)
		}
		boom := xerrors.New("boom")
		_, err := forkModelMediaTool{AgentTool: attach(fantasy.ToolResponse{}, boom)}.Run(context.Background(), fantasy.ToolCall{})
		require.ErrorIs(t, err, boom)
	})

	t.Run("WrapsNativeOnly", func(t *testing.T) {
		t.Parallel()
		native := attach(fantasy.ToolResponse{}, nil)
		is := func(tool fantasy.AgentTool) bool {
			fake, ok := tool.(forkCLIFakeTool)
			return ok && fake.inputs == native.inputs
		}
		read := forkCLITool("read_file")
		env := turnEnvironment{Tools: []fantasy.AgentTool{read, native}}
		tools := forkWithModelMediaTool(env)
		require.Same(t, read, tools[0])
		wrapped, ok := tools[1].(forkModelMediaTool)
		require.True(t, ok, "the native attach_file is marked")
		require.True(t, is(wrapped.AgentTool))
		require.True(t, is(env.Tools[1]), "the input is unchanged")
		require.True(t, is(forkCLIUnwrapTool(tools[1])))

		dynamic := forkCLITool(forkAttachFileToolName)
		tools = forkWithModelMediaTool(turnEnvironment{Tools: []fantasy.AgentTool{dynamic}, DynamicToolNames: map[string]bool{forkAttachFileToolName: true}})
		require.Same(t, dynamic, tools[0], "a dynamic tool is not marked")

		mcp := forkCLIMCPTool(forkAttachFileToolName, uuid.New())
		tools = forkWithModelMediaTool(turnEnvironment{Tools: []fantasy.AgentTool{mcp}})
		require.Same(t, mcp, tools[0], "an MCP tool is not marked")
	})
}

func TestForkModelMediaLimitViewedImages(t *testing.T) {
	t.Parallel()

	media := func(size int, mediaType, text string) fantasy.ToolResultOutputContent {
		return fantasy.ToolResultOutputContentMedia{
			Data:      base64.StdEncoding.EncodeToString(make([]byte, size)),
			MediaType: mediaType,
			Text:      text,
		}
	}
	turn := func(id, tool string, output fantasy.ToolResultOutputContent) []fantasy.Message {
		return []fantasy.Message{
			{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.ToolCallPart{ToolCallID: id, ToolName: tool}}},
			{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{fantasy.ToolResultPart{ToolCallID: id, Output: output}}},
		}
	}
	text := func(msg fantasy.Message) (string, bool) {
		output, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](forkModelMediaOutput(msg))
		return output.Text, ok
	}

	// Attached files and viewed images share the count, and each dropped
	// result gets the note of its tool.
	t.Run("SharedBudget", func(t *testing.T) {
		t.Parallel()
		var messages []fantasy.Message
		tools := make([]string, maxViewedImagesInPrompt+2)
		for i := range tools {
			tools[i] = viewImageToolName
			if i%2 == 0 {
				tools[i] = forkAttachFileToolName
			}
			messages = append(messages, turn(fmt.Sprint(i), tools[i], media(10, "image/png", fmt.Sprint("result ", i)))...)
		}
		out := limitViewedImages(messages, nil, nil)
		got, ok := text(out[1])
		require.True(t, ok)
		require.Equal(t, forkAttachedFileDroppedNote+"\n\nresult 0", got)
		got, ok = text(out[3])
		require.True(t, ok)
		require.Contains(t, got, "Call view_image again")
		for i := 2; i < len(tools); i++ {
			_, ok := text(out[2*i+1])
			require.False(t, ok, "result %d is kept", i)
		}
	})

	// An attached raster image over the image limit of the model gets its
	// own note. Other attached media is not bound by that limit.
	t.Run("ImageLimit", func(t *testing.T) {
		t.Parallel()
		model := routedModel("anthropic", "anthropic")
		limit, _ := viewImageSizeLimit(model)
		messages := slices.Concat(
			turn("pdf", forkAttachFileToolName, media(limit+1, "application/pdf", "pdf")),
			turn("png", forkAttachFileToolName, media(limit+1, "image/png", "png")),
		)
		out := limitViewedImages(messages, nil, &model)
		_, ok := text(out[1])
		require.False(t, ok, "a PDF is not bound by the image limit")
		got, ok := text(out[3])
		require.True(t, ok)
		require.Equal(t, fmt.Sprintf("[file omitted: %d bytes is larger than the image limit of %d bytes for this model.]\n\npng", limit+1, limit), got)
	})

	// Only images count toward the image limit of the prompt, so an
	// attached PDF does not push out an image.
	t.Run("ImageCount", func(t *testing.T) {
		t.Parallel()
		var messages []fantasy.Message
		for i := range maxImagesInPrompt - 1 {
			messages = append(messages, turn(fmt.Sprint("c", i), "computer", media(10, "image/png", ""))...)
		}
		n := len(messages)
		messages = slices.Concat(messages,
			turn("old", forkAttachFileToolName, media(10, "image/png", "old")),
			turn("new", forkAttachFileToolName, media(10, "image/png", "new")),
			turn("pdf1", forkAttachFileToolName, media(10, "application/pdf", "pdf1")),
			turn("pdf2", forkAttachFileToolName, media(10, "application/pdf", "pdf2")),
		)
		out := limitViewedImages(messages, nil, nil)
		got, ok := text(out[n+1])
		require.True(t, ok)
		require.Equal(t, forkAttachedFileDroppedNote+"\n\nold", got)
		for _, i := range []int{n + 3, n + 5, n + 7} {
			_, ok := text(out[i])
			require.False(t, ok, "result at %d is kept", i)
		}
	})

	// An attach_file text result is not media and is not counted.
	t.Run("TextResult", func(t *testing.T) {
		t.Parallel()
		messages := forkModelMediaTurn("a", forkAttachFileToolName, `{"ok":true}`)
		out := limitViewedImages(messages, nil, nil)
		require.Same(t, &messages[0], &out[0])
	})
}
