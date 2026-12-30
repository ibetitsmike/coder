package chatd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

const (
	forkCLIMediaReport   = "/home/coder/report.txt"
	forkCLIMediaDir      = "/home/coder/dir"
	forkCLIMediaOversize = "/home/coder/big.bin"
	forkCLIMediaUserMark = "user-result-marker-4b7e"
)

// forkCLIMediaConn serves attach_file reads by path. A directory and a
// path it does not know fail as a workspace read does.
type forkCLIMediaConn struct {
	*forkCLIParityConn
}

func (c forkCLIMediaConn) ReadFile(_ context.Context, path string, _, _ int64) (io.ReadCloser, string, error) {
	c.record("attach " + path)
	switch path {
	case forkCLIMediaReport:
		return io.NopCloser(strings.NewReader("report body\n")), "text/plain", nil
	case forkCLIMediaOversize:
		return io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("a"), 10<<20+1))), "application/octet-stream", nil
	case forkCLIMediaDir:
		return nil, "", xerrors.Errorf("open %s: is a directory", path)
	default:
		return nil, "", xerrors.Errorf("open %s: no such file or directory", path)
	}
}

type forkCLIMediaParity struct {
	*forkCLIParity
	db         database.Store
	toolCallID uuid.UUID
}

// newForkCLIMediaParity builds a parity fixture whose CLI path runs every
// call under one tool call ID, as the bash call that runs a script does.
func newForkCLIMediaParity(t *testing.T, b *forkCLIParityBase, chat database.Chat) *forkCLIMediaParity {
	t.Helper()
	b.server.agentConnFn = func(context.Context, uuid.UUID) (workspacesdk.AgentConn, func(), error) {
		return forkCLIMediaConn{b.conn}, func() {}, nil
	}
	p := &forkCLIMediaParity{forkCLIParity: newForkCLIParity(t, b.server, b.db, chat, b.conn, nil), db: b.db, toolCallID: uuid.New()}
	p.cli.ToolCallContext = func(ctx context.Context, _ fantasy.ToolCallContent) context.Context {
		return workspacesdk.WithToolCallID(ctx, p.toolCallID)
	}
	return p
}

func (p *forkCLIMediaParity) attachID() string { return p.entries["attach_file"].ID }

func (p *forkCLIMediaParity) dispatch(t *testing.T, inv forkCLIInvocation) forkCLIOutcome {
	t.Helper()
	return p.cli.Dispatch(chatdTestContext(t), forkCLITestGrant(t, p.cli), inv)
}

func (p *forkCLIMediaParity) files(t *testing.T) []database.GetChatFileMetadataByChatIDRow {
	t.Helper()
	files, err := p.db.GetChatFileMetadataByChatID(chatdTestContext(t), p.chat.ID)
	require.NoError(t, err)
	return files
}

// both runs input on the model path and then on the CLI path, and
// returns the request ID of the CLI call.
func (p *forkCLIMediaParity) both(t *testing.T, input string) (forkCLIParityModelOutcome, forkCLIParityEffects, forkCLIOutcome, forkCLIParityEffects, uuid.UUID) {
	t.Helper()
	var model forkCLIParityModelOutcome
	modelEffects := p.effects(t, func() string { return forkCLIParityModelCallID }, func() {
		model = p.runModel(t, "attach_file", input)
	})
	var cli forkCLIOutcome
	var requestID uuid.UUID
	cliEffects := p.effects(t, func() string { return requestID.String() }, func() {
		cli, requestID = p.runCLI(t, p.attachID(), input)
	})
	return model, modelEffects, cli, cliEffects, requestID
}

// forkCLIMediaResponse decodes an attach_file result and takes out its
// file ID, which differs between the paths.
func forkCLIMediaResponse(t *testing.T, text string) (map[string]any, string) {
	t.Helper()
	var resp map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &resp), text)
	id, _ := resp["file_id"].(string)
	delete(resp, "file_id")
	return resp, id
}

func TestForkCLIMediaAttachFile(t *testing.T) {
	t.Parallel()

	newParity := func(t *testing.T) *forkCLIMediaParity {
		t.Helper()
		b := newForkCLIParityBase(t)
		return newForkCLIMediaParity(t, b, b.rootChat(t, database.NullChatPlanMode{}))
	}

	// Both paths store the same file and return the same result. The CLI
	// file has the ID derived from the call, and the result names it.
	t.Run("Parity", func(t *testing.T) {
		t.Parallel()
		p := newParity(t)
		input := `{"path":"` + forkCLIMediaReport + `"}`
		model, modelEffects, cli, cliEffects, requestID := p.both(t, input)
		require.NoError(t, model.Err)
		require.NoError(t, cli.Err)
		require.Equal(t, forkclitool.CallCompleted, cli.Result.Status, cli.Result.Error)

		modelText, isErr := forkCLIParityModelText(t, model.Result)
		require.False(t, isErr, modelText)
		require.Len(t, cli.Result.Content, 1)
		modelResp, modelFileID := forkCLIMediaResponse(t, modelText)
		cliResp, cliFileID := forkCLIMediaResponse(t, cli.Result.Content[0].Text)
		require.Equal(t, modelResp, cliResp)
		wantID := forkCLIFileID(p.chat.ID, p.toolCallID, requestID, 0)
		require.Equal(t, wantID.String(), cliFileID)
		require.NotEqual(t, modelFileID, cliFileID)

		require.Equal(t, modelEffects.Conn, cliEffects.Conn)
		require.Equal(t, []string{"attach " + forkCLIMediaReport}, cliEffects.Conn)
		require.Len(t, cliEffects.Hooks, len(modelEffects.Hooks))
		for i := range modelEffects.Hooks {
			require.Equal(t, modelEffects.Hooks[i].Type, cliEffects.Hooks[i].Type)
			require.Equal(t, modelEffects.Hooks[i].Input, cliEffects.Hooks[i].Input)
		}

		files := p.files(t)
		require.Len(t, files, 2, "each path links one file to the chat")
		byID := map[string]database.GetChatFileMetadataByChatIDRow{}
		for _, f := range files {
			byID[f.ID.String()] = f
		}
		modelFile, cliFile := byID[modelFileID], byID[cliFileID]
		require.Equal(t, p.chat.OwnerID, cliFile.OwnerID)
		ws, err := p.db.GetWorkspaceByID(chatdTestContext(t), p.chat.WorkspaceID.UUID)
		require.NoError(t, err)
		require.Equal(t, ws.OrganizationID, cliFile.OrganizationID, "the file belongs to the workspace organization, as on the native path")
		for _, pair := range [][2]any{
			{modelFile.OwnerID, cliFile.OwnerID},
			{modelFile.OrganizationID, cliFile.OrganizationID},
			{modelFile.Name, cliFile.Name},
			{modelFile.Mimetype, cliFile.Mimetype},
			{modelFile.SizeBytes, cliFile.SizeBytes},
		} {
			require.Equal(t, pair[0], pair[1])
		}

		require.Equal(t, []forkclitool.Attachment{{
			FileID:    &wantID,
			Name:      cliFile.Name,
			MediaType: cliFile.Mimetype,
			SizeBytes: cliFile.SizeBytes,
			Kind:      forkclitool.AttachmentKindFile,
			State:     forkclitool.AttachmentAttached,
		}}, cli.Result.Attachments)
		require.Empty(t, cli.Result.Notices)
	})

	// --no-attach still saves the file to the chat, under the state saved.
	t.Run("NoAttach", func(t *testing.T) {
		t.Parallel()
		p := newParity(t)
		inv := forkCLITestCallID(p.attachID(), `{"path":"`+forkCLIMediaReport+`"}`)
		inv.NoAttach = true
		out := p.dispatch(t, inv)
		require.NoError(t, out.Err)
		require.Equal(t, forkclitool.CallCompleted, out.Result.Status, out.Result.Error)
		require.Len(t, out.Result.Attachments, 1)
		require.Equal(t, forkclitool.AttachmentSaved, out.Result.Attachments[0].State)
		wantID := forkCLIFileID(p.chat.ID, p.toolCallID, inv.RequestID, 0)
		require.Equal(t, &wantID, out.Result.Attachments[0].FileID)
		files := p.files(t)
		require.Len(t, files, 1)
		require.Equal(t, wantID, files[0].ID)
	})

	// A call that runs again stores no second file and names the same
	// one. Another call stores its own file.
	t.Run("Idempotent", func(t *testing.T) {
		t.Parallel()
		p := newParity(t)
		inv := forkCLITestCallID(p.attachID(), `{"path":"`+forkCLIMediaReport+`"}`)
		first := p.dispatch(t, inv)
		require.NoError(t, first.Err)
		require.Equal(t, forkclitool.CallCompleted, first.Result.Status, first.Result.Error)
		again := p.dispatch(t, inv)
		require.NoError(t, again.Err)
		require.Equal(t, forkclitool.CallCompleted, again.Result.Status, again.Result.Error)
		require.Equal(t, first.Result.Content, again.Result.Content)
		require.Equal(t, first.Result.Attachments, again.Result.Attachments)
		require.Len(t, p.files(t), 1, "a rerun stores no second file")

		other := p.dispatch(t, forkCLITestCallID(p.attachID(), `{"path":"`+forkCLIMediaReport+`"}`))
		require.NoError(t, other.Err)
		require.Len(t, other.Result.Attachments, 1)
		require.NotEqual(t, *first.Result.Attachments[0].FileID, *other.Result.Attachments[0].FileID)
		require.Len(t, p.files(t), 2)
	})

	// A refused file is refused with the same text on both paths, and
	// neither path stores a file.
	t.Run("Denials", func(t *testing.T) {
		t.Parallel()
		for name, input := range map[string]string{
			"EmptyPath": `{"path":""}`,
			"Missing":   `{"path":"/home/coder/missing.txt"}`,
			"Directory": `{"path":"` + forkCLIMediaDir + `"}`,
			"Oversize":  `{"path":"` + forkCLIMediaOversize + `"}`,
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				p := newParity(t)
				model, modelEffects, cli, cliEffects, _ := p.both(t, input)
				requireForkCLIParityRejected(t, model, modelEffects, cli, cliEffects, forkclitool.CallError, forkclitool.ErrorToolFailed)
				require.Empty(t, cli.Result.Attachments)
				require.Empty(t, p.files(t))
			})
		}
	})

	// Without a stable tool call ID the CLI path refuses the file, so a
	// retry could not store it twice.
	t.Run("KeyMissing", func(t *testing.T) {
		t.Parallel()
		for name, setup := range map[string]func(*forkCLIMediaParity){
			"NoToolCallID": func(p *forkCLIMediaParity) { p.cli.ToolCallContext = nil },
			"Flagged":      func(p *forkCLIMediaParity) { p.cli.fileKeyMissing = true },
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				p := newParity(t)
				setup(p)
				out := p.dispatch(t, forkCLITestCallID(p.attachID(), `{"path":"`+forkCLIMediaReport+`"}`))
				require.NoError(t, out.Err)
				requireForkCLIError(t, out, forkclitool.CallError, forkclitool.ErrorToolFailed)
				require.Equal(t, errForkCLIFileKeyMissing.Error(), out.Result.Error.Message)
				require.Empty(t, out.Result.Attachments)
				require.Empty(t, p.files(t))
			})
		}
	})

	// The calls of one bash call store at most forkCLIBashMaxFiles. A call
	// over the bound is refused and stores no file.
	t.Run("FileCap", func(t *testing.T) {
		t.Parallel()
		p := newParity(t)
		var slots forkCLIFileSlots
		attach := func() forkCLIOutcome {
			inv := forkCLITestCallID(p.attachID(), `{"path":"`+forkCLIMediaReport+`"}`)
			inv.Files = &slots
			return p.dispatch(t, inv)
		}
		for range forkCLIBashMaxFiles {
			out := attach()
			require.NoError(t, out.Err)
			require.Equal(t, forkclitool.CallCompleted, out.Result.Status, out.Result.Error)
			require.Len(t, out.Result.Attachments, 1)
		}
		out := attach()
		require.NoError(t, out.Err)
		requireForkCLIError(t, out, forkclitool.CallError, forkclitool.ErrorToolFailed)
		require.Equal(t, errForkCLIFileCap.Error(), out.Result.Error.Message)
		require.Empty(t, out.Result.Attachments)
		require.Len(t, p.files(t), forkCLIBashMaxFiles, "a call over the bound stores no file")

		// A call of another bash call has its own bound.
		other := p.dispatch(t, forkCLITestCallID(p.attachID(), `{"path":"`+forkCLIMediaReport+`"}`))
		require.Equal(t, forkclitool.CallCompleted, other.Result.Status, other.Result.Error)
	})
}

// TestForkCLIMediaSecretWithheld runs attach_file in a chat with a secret
// answer. Neither path stores a file, both give the same note, and the CLI
// result is an error that says so.
func TestForkCLIMediaSecretWithheld(t *testing.T) {
	t.Parallel()
	ctx := chatdTestContext(t)
	b := newForkCLIParityBase(t, withInternalTestServerExperiments(codersdk.Experiments{codersdk.ExperimentForkNestedSubagents}))
	child := b.spawnChild(t, b.rootChat(t, database.NullChatPlanMode{}), map[string]any{})
	fdb, err := forkdb.From(b.db)
	require.NoError(t, err)
	require.NoError(t, fdb.InsertChatSecretAnswer(ctx, forkdb.InsertChatSecretAnswerParams{
		ChatID: child.ID, ToolCallID: "ask", Value: "secret-value-91c2",
	}))
	p := newForkCLIMediaParity(t, b, child)
	switch tool := findToolByName(p.env.Tools, "attach_file"); tool.(type) {
	case secretAnswerTool:
	default:
		t.Fatalf("attach_file is not wrapped for secret answers: %T", tool)
	}

	model, _, cli, _, _ := p.both(t, `{"path":"`+forkCLIMediaReport+`"}`) //nolint:dogsled // Only the two outcomes matter here.
	require.NoError(t, model.Err)
	require.NoError(t, cli.Err)
	modelText, isErr := forkCLIParityModelText(t, model.Result)
	require.True(t, isErr, modelText)
	require.Equal(t, attachWithheldNote, modelText)
	require.Empty(t, model.Result.ClientMetadata)
	requireForkCLIError(t, cli, forkclitool.CallError, forkclitool.ErrorToolFailed)
	require.Equal(t, attachWithheldNote, cli.Result.Error.Message)
	require.Empty(t, cli.Result.Attachments)
	require.Empty(t, p.files(t), "neither path stores a file")
}

// TestForkCLIMediaStore covers the checks of a stored file that no tool
// result shows: a row under the call's ID that the chat may not reuse,
// and a chat that cannot store files.
func TestForkCLIMediaStore(t *testing.T) {
	t.Parallel()
	data := []byte("hello\n")

	type fixture struct {
		b          *forkCLIParityBase
		fdb        forkdb.Store
		chat       database.Chat
		wsOrg      uuid.UUID
		toolCallID uuid.UUID
		media      *forkCLIMedia
	}
	setup := func(t *testing.T) fixture {
		t.Helper()
		b := newForkCLIParityBase(t)
		fdb, err := forkdb.From(b.db)
		require.NoError(t, err)
		chat := b.rootChat(t, database.NullChatPlanMode{})
		ws, err := b.db.GetWorkspaceByID(chatdTestContext(t), chat.WorkspaceID.UUID)
		require.NoError(t, err)
		return fixture{b: b, fdb: fdb, chat: chat, wsOrg: ws.OrganizationID, toolCallID: uuid.New(), media: &forkCLIMedia{requestID: uuid.New()}}
	}
	store := func(t *testing.T, f fixture, chat database.Chat) (chattool.AttachmentMetadata, error) {
		t.Helper()
		ctx := workspacesdk.WithToolCallID(chatdTestContext(t), f.toolCallID)
		return f.b.server.forkCLIStoreAttachment(ctx, f.media, chat, "a.txt", "a.txt", data)
	}
	id := func(f fixture) uuid.UUID { return forkCLIFileID(f.chat.ID, f.toolCallID, f.media.requestID, 0) }
	insert := func(t *testing.T, f fixture, ownerID, orgID uuid.UUID) {
		t.Helper()
		_, err := f.fdb.InsertChatFileIfAbsent(chatdTestContext(t), forkdb.InsertChatFileIfAbsentParams{
			ID: id(f), OwnerID: ownerID, OrganizationID: orgID, Name: "a.txt", Mimetype: "text/plain", Data: data,
		})
		require.NoError(t, err)
	}
	linked := func(t *testing.T, f fixture, chatID uuid.UUID) []database.GetChatFileMetadataByChatIDRow {
		t.Helper()
		files, err := f.b.db.GetChatFileMetadataByChatID(chatdTestContext(t), chatID)
		require.NoError(t, err)
		return files
	}

	t.Run("ReusesOwnRow", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		insert(t, f, f.chat.OwnerID, f.wsOrg)
		got, err := store(t, f, f.chat)
		require.NoError(t, err)
		require.Equal(t, id(f), got.FileID)
		require.Len(t, linked(t, f, f.chat.ID), 1)
		require.Equal(t, forkclitool.AttachmentAttached, f.media.attachments()[0].State)
	})

	t.Run("AnotherOwner", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		other := dbgen.User(t, f.b.db, database.User{})
		insert(t, f, other.ID, f.wsOrg)
		_, err := store(t, f, f.chat)
		require.ErrorIs(t, err, chatstate.ErrChatFileUnavailable)
		require.Empty(t, linked(t, f, f.chat.ID))
		require.Empty(t, f.media.attachments())
	})

	t.Run("AnotherOrganization", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		org := dbgen.Organization(t, f.b.db, database.Organization{})
		insert(t, f, f.chat.OwnerID, org.ID)
		_, err := store(t, f, f.chat)
		require.ErrorIs(t, err, chatstate.ErrChatFileUnavailable)
		require.Empty(t, linked(t, f, f.chat.ID))
	})

	t.Run("LinkedToAnotherChat", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		insert(t, f, f.chat.OwnerID, f.wsOrg)
		otherChat := f.b.rootChat(t, database.NullChatPlanMode{})
		require.NoError(t, chatstate.LinkFiles(chatdTestContext(t), f.b.db, otherChat.ID, []uuid.UUID{id(f)}, 10))
		_, err := store(t, f, f.chat)
		require.ErrorIs(t, err, chatstate.ErrChatFileUnavailable)
		require.Empty(t, linked(t, f, f.chat.ID))
		require.Len(t, linked(t, f, otherChat.ID), 1)
	})

	// The file takes the workspace organization, as on the native path,
	// even when the chat names another one.
	t.Run("WorkspaceOrganization", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		chat := f.chat
		chat.OrganizationID = uuid.New()
		_, err := store(t, f, chat)
		require.NoError(t, err)
		file, err := f.b.db.GetChatFileByID(chatdTestContext(t), id(f))
		require.NoError(t, err)
		require.Equal(t, f.wsOrg, file.OrganizationID)
	})

	t.Run("NoWorkspace", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		chat := f.chat
		chat.WorkspaceID = uuid.NullUUID{}
		_, err := store(t, f, chat)
		require.ErrorContains(t, err, "requires a workspace")
		require.Empty(t, linked(t, f, f.chat.ID))
	})

	t.Run("KeyMissing", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		for name, run := range map[string]func() error{
			"NoToolCallID": func() error {
				_, err := f.b.server.forkCLIStoreAttachment(chatdTestContext(t), f.media, f.chat, "a.txt", "a.txt", data)
				return err
			},
			"NilToolCallID": func() error {
				ctx := workspacesdk.WithToolCallID(chatdTestContext(t), uuid.Nil)
				_, err := f.b.server.forkCLIStoreAttachment(ctx, f.media, f.chat, "a.txt", "a.txt", data)
				return err
			},
			"NilRequestID": func() error {
				ctx := workspacesdk.WithToolCallID(chatdTestContext(t), f.toolCallID)
				_, err := f.b.server.forkCLIStoreAttachment(ctx, &forkCLIMedia{}, f.chat, "a.txt", "a.txt", data)
				return err
			},
			"Flagged": func() error {
				ctx := workspacesdk.WithToolCallID(chatdTestContext(t), f.toolCallID)
				_, err := f.b.server.forkCLIStoreAttachment(ctx, &forkCLIMedia{requestID: uuid.New(), keyMissing: true}, f.chat, "a.txt", "a.txt", data)
				return err
			},
		} {
			require.ErrorIs(t, run(), errForkCLIFileKeyMissing, name)
		}
		require.Empty(t, linked(t, f, f.chat.ID))
	})
}

// The types of main before attachments had a state, as a workspace agent
// built from it decodes a call result: strictly.
type (
	forkCLIOldCallResult struct {
		Version     string                 `json:"version"`
		RequestID   uuid.UUID              `json:"request_id"`
		ToolID      string                 `json:"tool_id"`
		Status      string                 `json:"status"`
		Content     []forkCLIOldContent    `json:"content,omitempty"`
		Attachments []forkCLIOldAttachment `json:"attachments,omitempty"`
		Notices     []string               `json:"notices,omitempty"`
		Error       *forkCLIOldError       `json:"error,omitempty"`
	}
	forkCLIOldContent struct {
		Type string          `json:"type"`
		Text string          `json:"text,omitempty"`
		JSON json.RawMessage `json:"json,omitempty"`
	}
	forkCLIOldAttachment struct {
		FileID    uuid.UUID `json:"file_id"`
		Name      string    `json:"name"`
		MediaType string    `json:"media_type"`
	}
	forkCLIOldError struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		ExitCode  int    `json:"exit_code"`
		Retryable bool   `json:"retryable"`
	}
)

func forkCLIOldDecode(raw []byte) (forkCLIOldCallResult, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var out forkCLIOldCallResult
	err := dec.Decode(&out)
	return out, err
}

// forkCLIMediaTool records one attachment, saved under --no-attach, and
// returns a user-only result that holds forkCLIMediaUserMark.
func forkCLIMediaTool(fileID uuid.UUID) forkCLIFakeTool {
	tool := newForkCLITestTool("todo_read")
	tool.run = func(ctx context.Context, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
		m := forkCLIMediaFrom(ctx)
		state := forkclitool.AttachmentAttached
		if m.noAttach {
			state = forkclitool.AttachmentSaved
		}
		m.record(forkclitool.Attachment{
			FileID: &fileID, Name: "report.pdf", MediaType: "application/pdf",
			SizeBytes: 4, Kind: forkclitool.AttachmentKindFile, State: state,
		})
		return chattool.WithUserResult(fantasy.NewTextResponse("ran todo_read"), map[string]string{"ui": forkCLIMediaUserMark}), nil
	}
	return tool
}

func TestForkCLIWireResult(t *testing.T) {
	t.Parallel()
	fileID := uuid.New()
	attachment := forkclitool.Attachment{FileID: &fileID, Name: "report.pdf", MediaType: "application/pdf", SizeBytes: 4, Kind: forkclitool.AttachmentKindFile, State: forkclitool.AttachmentSaved}
	result := forkclitool.CallResult{
		Version:     forkclitool.Version,
		RequestID:   uuid.New(),
		ToolID:      "builtin:attach_file",
		Status:      forkclitool.CallError,
		Content:     []forkclitool.Content{{Type: "text", Text: "body"}},
		Attachments: []forkclitool.Attachment{attachment},
		Notices:     []string{"first"},
		Error:       forkclitool.NewError(forkclitool.ErrorToolFailed, "failed"),
	}
	original, err := json.Marshal(result)
	require.NoError(t, err)

	bare := result
	bare.Attachments = nil
	require.Equal(t, bare, forkCLISummarizedResult(bare), "a result with no attachment is unchanged")

	wire := forkCLISummarizedResult(result)
	require.Nil(t, wire.Attachments)
	require.Equal(t, []string{"first", "saved report.pdf (application/pdf, file " + fileID.String() + ")"}, wire.Notices)
	require.Equal(t, result.Status, wire.Status)
	require.Equal(t, result.Error, wire.Error)
	require.Equal(t, result.Content, wire.Content)
	after, err := json.Marshal(result)
	require.NoError(t, err)
	require.JSONEq(t, string(original), string(after), "the input is not changed")
}

// TestForkCLIMediaWireOldAgent sends results to the agent as an agent from
// main would decode them. Without full results every frame decodes
// strictly into main's types and names the file in a notice. The
// user-only result is on no frame.
func TestForkCLIMediaWireOldAgent(t *testing.T) {
	t.Parallel()
	fileID := uuid.New()

	t.Run("LiveCall", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, nil, forkCLIMediaTool(fileID)))
		_, peer := h.startBridged(ctx, t)

		var frameID uint64
		for _, noAttach := range []bool{false, true} {
			req := forkCLIBridgeCallRequest(uuid.New(), "todo_read", `{}`)
			req.NoAttach = noAttach
			frameID++
			frame := peer.do(ctx, frameID, forkclitool.MethodCall, req)
			require.Nil(t, frame.Error)
			require.NotContains(t, string(frame.Result), forkCLIMediaUserMark)
			require.NotContains(t, string(frame.Result), "user_result")
			old, err := forkCLIOldDecode(frame.Result)
			require.NoError(t, err, string(frame.Result))
			require.Equal(t, string(forkclitool.CallCompleted), old.Status)
			require.Nil(t, old.Error)
			require.Empty(t, old.Attachments)
			state := "attached"
			if noAttach {
				state = "saved"
			}
			require.Equal(t, []string{state + " report.pdf (application/pdf, file " + fileID.String() + ")"}, old.Notices)
		}
	})

	// A bridge with full results sends the attachments, which main's types
	// cannot decode.
	t.Run("FullResults", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, nil, forkCLIMediaTool(fileID)))
		h.req.FullResults = true
		_, peer := h.startBridged(ctx, t)
		frame := peer.do(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), "todo_read", `{}`))
		require.NotContains(t, string(frame.Result), forkCLIMediaUserMark)
		result := forkCLIBridgeResult[forkclitool.CallResult](t, frame)
		require.Equal(t, []forkclitool.Attachment{{
			FileID: &fileID, Name: "report.pdf", MediaType: "application/pdf",
			SizeBytes: 4, Kind: forkclitool.AttachmentKindFile, State: forkclitool.AttachmentAttached,
		}}, result.Attachments)
		require.Empty(t, result.Notices)
		_, err := forkCLIOldDecode(frame.Result)
		require.Error(t, err, "main's types reject the new attachment fields")
	})

	// The journal keeps the full result and the user-only result. A
	// replay returns the full result, and its wire form decodes as a live
	// call's does.
	t.Run("Replay", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		tool := forkCLIMediaTool(fileID)
		c := f.coordinator(t, newForkCLITestDispatcher(t, nil, tool), f.scope(t))
		inv := forkCLITestCall("todo_read", `{"n":1}`)
		first := c.Call(ctx, inv)
		require.NoError(t, first.Err)
		require.Len(t, first.Result.Attachments, 1)
		replay := c.Call(ctx, inv)
		require.NoError(t, replay.Err)
		require.Equal(t, first.Result, replay.Result)
		require.Len(t, tool.calls(), 1, "a replay does not run the tool")

		row, ok := f.row(ctx, t, inv.RequestID)
		require.True(t, ok)
		require.Contains(t, string(row.Result.RawMessage), forkCLIMediaUserMark, "the journal keeps the user-only result")
		require.Contains(t, string(row.Result.RawMessage), `"size_bytes"`, "the journal keeps the full attachment")

		for _, result := range []forkclitool.CallResult{first.Result, replay.Result} {
			raw, err := json.Marshal(forkCLISummarizedResult(result))
			require.NoError(t, err)
			require.NotContains(t, string(raw), forkCLIMediaUserMark)
			old, err := forkCLIOldDecode(raw)
			require.NoError(t, err, string(raw))
			require.Equal(t, string(forkclitool.CallCompleted), old.Status)
			require.Equal(t, []string{"attached report.pdf (application/pdf, file " + fileID.String() + ")"}, old.Notices)
		}
	})
}
