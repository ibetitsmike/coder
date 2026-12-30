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
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprovider"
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
	return f.runModel(t, rows, prompt, routedModel("anthropic", "anthropic"))
}

// runModel builds prompt for model from rows and a tool row for each
// result of prompt that rows lack. Those rows are written by the server,
// as a step writes its tool results.
func (f *forkModelMediaFixture) runModel(t *testing.T, rows []database.ChatMessage, prompt []fantasy.Message, model chatprovider.Model) []fantasy.Message {
	t.Helper()
	have := map[string]bool{}
	for _, row := range rows {
		if row.Role != database.ChatMessageRoleTool {
			continue
		}
		parts, err := chatprompt.ParseContent(row)
		require.NoError(t, err)
		for _, part := range parts {
			have[part.ToolCallID] = true
		}
	}
	rows = slices.Clone(rows)
	for _, msg := range prompt {
		for _, part := range msg.Content {
			if result, ok := toolResultPartOf(part); ok && !have[result.ToolCallID] {
				rows = append(rows, forkModelMediaToolRow(t, result.ToolCallID, uuid.NullUUID{}))
			}
		}
	}
	logger := slogtest.Make(t, &slogtest.Options{IgnoreErrors: true})
	return f.srv.forkResultMedia(chatdTestContext(t), logger, f.chat, rows, prompt, model)
}

// forkModelMediaToolRow is a tool row with the result of callID. A row
// that a client posted has createdBy.
func forkModelMediaToolRow(t *testing.T, callID string, createdBy uuid.NullUUID) database.ChatMessage {
	t.Helper()
	content, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{
		codersdk.ChatMessageToolResult(callID, "", json.RawMessage(`{}`), false, false),
	})
	require.NoError(t, err)
	return database.ChatMessage{
		Role:           database.ChatMessageRoleTool,
		Visibility:     database.ChatMessageVisibilityBoth,
		Content:        content,
		ContentVersion: chatprompt.CurrentContentVersion,
		CreatedBy:      createdBy,
	}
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

	// A client posts the result of a dynamic tool, which can have the name
	// attach_file on a turn without the native one. Its marker is text, so
	// it is left as is and no file is read.
	t.Run("ClientResult", func(t *testing.T) {
		t.Parallel()
		f := newForkModelMediaFixture(t)
		id := f.file(t, "image/png", png)
		prompt := forkModelMediaTurn("a", forkAttachFileToolName, forkModelMediaResult(id))
		rows := []database.ChatMessage{
			forkModelMediaRow(t, database.ChatMessageVisibilityBoth, id),
			forkModelMediaToolRow(t, "a", uuid.NullUUID{UUID: f.chat.OwnerID, Valid: true}),
		}

		out := f.run(t, rows, prompt)

		require.Same(t, &prompt[0], &out[0])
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
			{"NotAnImage", f.file(t, "application/pdf", []byte("%PDF-1.4")), true, "[file not shown: only PNG, JPEG, GIF and WebP images are shown.]"},
			{"OtherImage", f.file(t, "image/bmp", []byte("BM")), true, "[file not shown: only PNG, JPEG, GIF and WebP images are shown.]"},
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

	// The model can change between turns, so a build checks the type
	// against the model of the turn.
	t.Run("ModelRefuses", func(t *testing.T) {
		t.Parallel()
		f := newForkModelMediaFixture(t)
		id := f.file(t, "image/png", png)
		prompt := forkModelMediaTurn("a", forkAttachFileToolName, forkModelMediaResult(id))
		out := f.runModel(t, []database.ChatMessage{forkModelMediaRow(t, database.ChatMessageVisibilityBoth, id)}, prompt, routedModel("none", "none"))
		require.Equal(t, fantasy.ToolResultOutputContentText{
			Text: "[file not shown: this model does not accept image/png files.]\n\n" + forkModelMediaResult(id),
		}, forkModelMediaOutput(out[1]))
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
			"Bytes": {5, "image/png", maxViewedImageBytesInPrompt/4 + 1},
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

	// A build does not check the image itself, because attach_file checked
	// it once. A marked result of a stored file that is no image at all is
	// still delivered.
	t.Run("NoDecode", func(t *testing.T) {
		t.Parallel()
		f := newForkModelMediaFixture(t)
		garbage := []byte("\x89PNG\r\n\x1a\nnot an image")
		id := f.file(t, "image/png", garbage)
		prompt := forkModelMediaTurn("a", forkAttachFileToolName, forkModelMediaResult(id))
		out := f.run(t, []database.ChatMessage{forkModelMediaRow(t, database.ChatMessageVisibilityBoth, id)}, prompt)
		media, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](forkModelMediaOutput(out[1]))
		require.True(t, ok)
		require.Equal(t, base64.StdEncoding.EncodeToString(garbage), media.Data)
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
	// stored returns a load that returns data as a file of mediaType and
	// counts its calls.
	stored := func(mediaType string, data []byte) (func(context.Context, uuid.UUID) (database.ChatFile, error), *int) {
		calls := new(int)
		return func(_ context.Context, id uuid.UUID) (database.ChatFile, error) {
			*calls++
			return database.ChatFile{ID: id, Mimetype: mediaType, Data: data}, nil
		}, calls
	}
	result := func(id, mediaType string) string {
		return fmt.Sprintf(`{"ok":true,"file_id":%q,"media_type":%q}`, id, mediaType)
	}

	t.Run("Marks", func(t *testing.T) {
		t.Parallel()
		id := uuid.New()
		resp := fantasy.NewTextResponse(result(id.String(), "image/png"))
		resp.Metadata = "attachments"
		load, calls := stored("image/png", testPNG(t, 4, 4))
		tool := forkModelMediaTool{AgentTool: attach(resp, nil), load: load}
		require.Equal(t, "Attach a file."+forkModelMediaDescription, tool.Info().Description)

		got, err := tool.Run(context.Background(), fantasy.ToolCall{})
		require.NoError(t, err)
		require.JSONEq(t, fmt.Sprintf(`{"ok":true,"file_id":%q,"media_type":"image/png","model_media":true}`, id), got.Content)
		require.Equal(t, "attachments", got.Metadata)
		require.Equal(t, 1, *calls)
		marked, ok := forkMarkedAttachment(got.Content)
		require.True(t, ok)
		require.Equal(t, id, marked)
	})

	// Only a raster image becomes model media. A PDF or a text file keeps
	// the plain result, and the file is not read.
	t.Run("PlainResult", func(t *testing.T) {
		t.Parallel()
		for _, mediaType := range []string{"application/pdf", "text/plain", "text/plain; charset=utf-8", ""} {
			resp := fantasy.NewTextResponse(result(uuid.NewString(), mediaType))
			load, calls := stored(mediaType, []byte("%PDF-1.4"))
			got, err := forkModelMediaTool{AgentTool: attach(resp, nil), load: load}.Run(context.Background(), fantasy.ToolCall{})
			require.NoError(t, err)
			require.Equal(t, resp, got, mediaType)
			require.Zero(t, *calls, mediaType)
		}
	})

	// An image that fails the view_image check gets a reason instead of
	// the marker, and the attach still succeeds.
	t.Run("NotShown", func(t *testing.T) {
		t.Parallel()
		image := func(mediaType string, data []byte) func(context.Context, uuid.UUID) (database.ChatFile, error) {
			load, _ := stored(mediaType, data)
			return load
		}
		for name, tc := range map[string]struct {
			fileID    string
			mediaType string
			load      func(context.Context, uuid.UUID) (database.ChatFile, error)
			reason    string
		}{
			"DecodeFails": {mediaType: "image/png", load: image("image/png", testPNGHeader(4, 4)), reason: "it is not a valid image/png image"},
			"TooWide":     {mediaType: "image/png", load: image("image/png", testPNGHeader(viewImageMaxDimension+1, 1)), reason: "pixels per side"},
			"Animated":    {mediaType: "image/webp", load: image("image/webp", testWebPANMF(9, 10)), reason: "it is an animated image/webp image"},
			"OtherImage":  {mediaType: "image/bmp", load: image("image/bmp", []byte("BM")), reason: "only PNG, JPEG, GIF and WebP images are shown"},
			"LoadFails": {mediaType: "image/png", load: func(context.Context, uuid.UUID) (database.ChatFile, error) {
				return database.ChatFile{}, xerrors.New("boom")
			}, reason: "could not be read"},
			"NoLoad":    {mediaType: "image/png", reason: "could not be read"},
			"BadFileID": {fileID: "f", mediaType: "image/png", load: image("image/png", testPNG(t, 4, 4)), reason: "could not be read"},
		} {
			fileID := tc.fileID
			if fileID == "" {
				fileID = uuid.NewString()
			}
			resp := fantasy.NewTextResponse(result(fileID, tc.mediaType))
			got, err := forkModelMediaTool{AgentTool: attach(resp, nil), load: tc.load}.Run(context.Background(), fantasy.ToolCall{})
			require.NoError(t, err, name)
			require.False(t, got.IsError, name)
			var fields map[string]any
			require.NoError(t, json.Unmarshal([]byte(got.Content), &fields), name)
			require.NotContains(t, fields, forkModelMediaField, name)
			require.Equal(t, true, fields["ok"], name)
			require.Contains(t, fields[forkNotShownField], tc.reason, name)
			_, ok := forkMarkedAttachment(got.Content)
			require.False(t, ok, name)
		}
	})

	t.Run("LeavesOthers", func(t *testing.T) {
		t.Parallel()
		image := fantasy.NewImageResponse([]byte("x"), "image/png")
		image.Content = `{"ok":true}`
		for name, resp := range map[string]fantasy.ToolResponse{
			"Error":   fantasy.NewTextErrorResponse(result(uuid.NewString(), "image/png")),
			"NotOK":   fantasy.NewTextResponse(`{"ok":false,"media_type":"image/png"}`),
			"NotJSON": fantasy.NewTextResponse("attached"),
			"Image":   image,
		} {
			load, calls := stored("image/png", testPNG(t, 4, 4))
			got, err := forkModelMediaTool{AgentTool: attach(resp, nil), load: load}.Run(context.Background(), fantasy.ToolCall{})
			require.NoError(t, err)
			require.Equal(t, resp, got, name)
			require.Zero(t, *calls, name)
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
		load, _ := stored("image/png", nil)
		read := forkCLITool("read_file")
		env := turnEnvironment{Tools: []fantasy.AgentTool{read, native}}
		tools := forkWithModelMediaTool(env, load)
		require.Same(t, read, tools[0])
		wrapped, ok := tools[1].(forkModelMediaTool)
		require.True(t, ok, "the native attach_file is marked")
		require.True(t, is(wrapped.AgentTool))
		require.NotNil(t, wrapped.load)
		require.True(t, is(env.Tools[1]), "the input is unchanged")
		require.True(t, is(forkCLIUnwrapTool(tools[1])))

		dynamic := forkCLITool(forkAttachFileToolName)
		tools = forkWithModelMediaTool(turnEnvironment{Tools: []fantasy.AgentTool{dynamic}, DynamicToolNames: map[string]bool{forkAttachFileToolName: true}}, load)
		require.Same(t, dynamic, tools[0], "a dynamic tool is not marked")

		mcp := forkCLIMCPTool(forkAttachFileToolName, uuid.New())
		tools = forkWithModelMediaTool(turnEnvironment{Tools: []fantasy.AgentTool{mcp}}, load)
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

	// An attached image over the image limit of the model gets its own
	// note.
	t.Run("ImageLimit", func(t *testing.T) {
		t.Parallel()
		model := routedModel("anthropic", "anthropic")
		limit, _ := viewImageSizeLimit(model)
		messages := turn("png", forkAttachFileToolName, media(limit+1, "image/png", "png"))
		out := limitViewedImages(messages, nil, &model)
		got, ok := text(out[1])
		require.True(t, ok)
		require.Equal(t, fmt.Sprintf("[image omitted: %d bytes is larger than the image limit of %d bytes for this model.]\n\npng", limit+1, limit), got)
	})

	// An attach_file text result is not media and is not counted.
	t.Run("TextResult", func(t *testing.T) {
		t.Parallel()
		messages := forkModelMediaTurn("a", forkAttachFileToolName, `{"ok":true}`)
		out := limitViewedImages(messages, nil, nil)
		require.Same(t, &messages[0], &out[0])
	})

	// A caller-supplied view_image owns the name while fork-view-image is
	// off. Its results stay, but they count toward the image limit, so an
	// attached image still gets dropped, in the prompt and in compaction.
	t.Run("DynamicViewImage", func(t *testing.T) {
		t.Parallel()
		db, ps := dbtestutil.NewDB(t)
		server := newInternalTestServer(t, db, ps)
		ctx := chatdTestContext(t)
		user, org, modelConfig := seedInternalChatDeps(t, db)
		chat, err := server.CreateChat(ctx, CreateOptions{OrganizationID: org.ID, OwnerID: user.ID, Title: "view", ModelConfigID: modelConfig.ID, InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("hello")}})
		require.NoError(t, err)
		require.NoError(t, WaitUntilIdleForTest(ctx, server))
		chat.DynamicTools = pqtype.NullRawMessage{RawMessage: json.RawMessage(`[{"name":"view_image"}]`), Valid: true}
		require.True(t, server.dynamicToolOwnsViewImage(chat, nil))

		prompt := turn("attach", forkAttachFileToolName, media(10, "image/png", "attach"))
		for i := range maxImagesInPrompt {
			prompt = append(prompt, turn(fmt.Sprint(i), viewImageToolName, media(10, "image/png", fmt.Sprint("view ", i)))...)
		}
		original := prompt
		model := routedModel("anthropic", "anthropic")
		_, err = server.appendForkTools(ctx, nil, chat, chat.LastModelConfigID, forkToolsWithModel(model, &prompt, nil))
		require.NoError(t, err)
		compaction := server.limitViewedImagesForModel(chat, nil, original, model)
		for name, out := range map[string][]fantasy.Message{"prompt": prompt, "compaction": compaction} {
			got, ok := text(out[1])
			require.True(t, ok, "the %s keeps the attached image", name)
			require.Equal(t, forkAttachedFileDroppedNote+"\n\nattach", got)
			for i := 1; i <= maxImagesInPrompt; i++ {
				_, ok := text(out[2*i+1])
				require.False(t, ok, "the %s drops view_image result %d", name, i-1)
			}
		}
	})
}
