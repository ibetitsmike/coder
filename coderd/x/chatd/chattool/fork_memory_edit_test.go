package chattool_test

// This file is fork code: it tests edit_memory on a real database, and the
// texts that depend on the memory tools of a chat.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
)

type memoryAuditEntry struct {
	action       database.AuditAction
	old, updated database.ChatProjectMemory
}

// editFixture is a project with the memory "deploy".
type editFixture struct {
	db      database.Store
	project database.ChatProject
	memory  database.ChatProjectMemory
	editor  uuid.UUID
	store   chattool.MemoryStore
	audits  *[]memoryAuditEntry
}

func newEditFixture(t *testing.T, body string) editFixture {
	t.Helper()
	db, _ := dbtestutil.NewDB(t)
	org := dbgen.Organization(t, db, database.Organization{})
	owner, editor := dbgen.User(t, db, database.User{}), dbgen.User(t, db, database.User{})
	project := dbgen.ChatProject(t, db, database.ChatProject{OrganizationID: org.ID, OwnerID: owner.ID})
	memory := dbgen.ChatProjectMemory(t, db, database.ChatProjectMemory{
		ProjectID: project.ID, OrganizationID: org.ID, CreatedBy: owner.ID, Name: "deploy", Description: "Deploy rules", Body: body,
	})
	audits := &[]memoryAuditEntry{}
	store := chattool.NewProjectMemoryStore(db, project.ID, org.ID, editor.ID, func(_ context.Context, action database.AuditAction, old, updated database.ChatProjectMemory) {
		*audits = append(*audits, memoryAuditEntry{action, old, updated})
	})
	return editFixture{db: db, project: project, memory: memory, editor: editor.ID, store: store, audits: audits}
}

func (f editFixture) row(ctx context.Context, t *testing.T) database.ChatProjectMemory {
	t.Helper()
	row, err := f.db.GetChatProjectMemoryByName(ctx, database.GetChatProjectMemoryByNameParams{ProjectID: f.project.ID, Name: "deploy"})
	require.NoError(t, err)
	return row.ChatProjectMemory
}

// edit runs edit_memory with a pair of search and replace.
func (f editFixture) edit(ctx context.Context, t *testing.T, search, replace string) fantasy.ToolResponse {
	t.Helper()
	input, err := json.Marshal(map[string]any{"name": "deploy", "edits": []map[string]string{{"search": search, "replace": replace}}})
	require.NoError(t, err)
	resp, err := chattool.EditMemory(f.store, "platform").Run(ctx, fantasy.ToolCall{Input: string(input)})
	require.NoError(t, err)
	return resp
}

func TestEditMemory(t *testing.T) {
	t.Parallel()

	const body = "Ship on Monday.\nAsk Alice.\nAsk Bob."
	cases := []struct {
		name, input string
		// wantErr is part of the error. The memory is then unchanged.
		wantErr         string
		wantDescription string
		wantBody        string
	}{
		{name: "Body", input: `{"name":" Deploy ","edits":[{"search":"Monday","replace":"Tuesday"}]}`, wantDescription: "Deploy rules", wantBody: "Ship on Tuesday.\nAsk Alice.\nAsk Bob."},
		{name: "Description", input: `{"name":"deploy","description":"New\n rules\u200b"}`, wantDescription: "New rules", wantBody: body},
		{name: "BothInOrder", input: `{"name":"deploy","description":"New","edits":[{"search":"Monday","replace":"Friday at noon"},{"search":"Friday at","replace":"Sunday"},{"search":"\nAsk Bob.","replace":""}]}`, wantDescription: "New", wantBody: "Ship on Sunday noon.\nAsk Alice."},
		{name: "NormalizesBody", input: `{"name":"deploy","edits":[{"search":"Ask Bob.","replace":"Ask\u200b Eve.\r\n\n"}]}`, wantDescription: "Deploy rules", wantBody: "Ship on Monday.\nAsk Alice.\nAsk Eve."},
		{name: "EmptySearch", input: `{"name":"deploy","edits":[{"search":"","replace":"x"}]}`, wantErr: "edit 1 of 1: search is empty"},
		{name: "MissingReplace", input: `{"name":"deploy","edits":[{"search":"Monday"}]}`, wantErr: "edit 1 of 1: replace is missing"},
		{name: "NoMatch", input: `{"name":"deploy","edits":[{"search":"Monday","replace":"Friday"},{"search":"Monday","replace":"Sunday"}]}`, wantErr: "edit 2 of 2: the search text is not in the body"},
		{name: "SeveralMatches", input: `{"name":"deploy","description":"New","edits":[{"search":"Ask","replace":"Tell"}]}`, wantErr: "edit 1 of 1: the search text occurs more than once"},
		{name: "SeveralMatchesAfterEdit", input: `{"name":"deploy","edits":[{"search":"Alice","replace":"Bob"},{"search":"Bob","replace":"Eve"}]}`, wantErr: "edit 2 of 2: the search text occurs more than once"},
		{name: "OverlappingMatches", input: `{"name":"deploy","edits":[{"search":"Monday","replace":"aaa"},{"search":"aa","replace":"b"}]}`, wantErr: "edit 2 of 2: the search text occurs more than once"},
		{name: "Nothing", input: `{"name":"deploy","description":" "}`, wantErr: "give a new description, edits, or both"},
		{name: "NoChange", input: `{"name":"deploy","description":"Deploy rules","edits":[{"search":"Monday","replace":"Monday\u200b"}]}`, wantErr: "already has this description and body"},
		{name: "EmptyBody", input: fmt.Sprintf(`{"name":"deploy","edits":[{"search":%q,"replace":""}]}`, body), wantErr: "body is required"},
		{name: "BodyTooLong", input: `{"name":"deploy","edits":[{"search":"Monday","replace":"` + strings.Repeat("x", chattool.MaxMemoryBodyBytes) + `"}]}`, wantErr: "body must be at most"},
		{name: "DescriptionTooLong", input: `{"name":"deploy","description":"` + strings.Repeat("d", chattool.MaxMemoryDescriptionChars+1) + `"}`, wantErr: "description must be at most"},
		{name: "InvisibleDescription", input: `{"name":"deploy","description":"\u200b"}`, wantErr: "description is required"},
		{name: "NotFound", input: `{"name":"other","description":"New"}`, wantErr: "memory was not found"},
		{name: "BadName", input: `{"name":"no spaces","description":"New"}`, wantErr: "must match"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			f := newEditFixture(t, body)
			response, result := runMemoryTool(t, chattool.EditMemory(f.store, "platform"), tc.input)
			row := f.row(ctx, t)
			if tc.wantErr != "" {
				require.True(t, response.IsError)
				require.Contains(t, response.Content, tc.wantErr)
				require.Equal(t, f.memory, row)
				require.Empty(t, *f.audits)
				return
			}
			require.Equal(t, map[string]any{"edited": "deploy"}, result)
			require.Equal(t, tc.wantDescription, row.Description)
			require.Equal(t, tc.wantBody, row.Body)
			require.Equal(t, f.editor, row.CreatedBy, "the last editor")
			require.False(t, row.CreatedAt.Before(f.memory.CreatedAt), "the time of the last change")
			require.Equal(t, []memoryAuditEntry{{database.AuditActionWrite, f.memory, row}}, *f.audits)
		})
	}

	t.Run("NoStore", func(t *testing.T) {
		t.Parallel()
		response, _ := runMemoryTool(t, chattool.EditMemory(nil, "platform"), `{"name":"deploy","description":"New"}`)
		require.True(t, response.IsError)
	})
}

func TestEditMemorySchema(t *testing.T) {
	t.Parallel()
	info := chattool.EditMemory(nil, "platform").Info()
	require.Equal(t, []string{"name"}, info.Required)
	raw, err := json.Marshal(info.Parameters)
	require.NoError(t, err)
	var parameters struct {
		Edits struct {
			Items struct {
				Properties map[string]struct{ Type string } `json:"properties"`
				Required   []string                         `json:"required"`
			} `json:"items"`
		} `json:"edits"`
	}
	require.NoError(t, json.Unmarshal(raw, &parameters))
	require.ElementsMatch(t, []string{"search", "replace"}, parameters.Edits.Items.Required, string(raw))
	require.Equal(t, "string", parameters.Edits.Items.Properties["replace"].Type, string(raw))
}

// Edits of different parts that run at the same time all survive.
func TestEditMemoryConcurrent(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	const editors = 8
	parts, want := make([]string, editors), make([]string, editors)
	for i := range editors {
		parts[i], want[i] = fmt.Sprintf("part-%d: old", i), fmt.Sprintf("part-%d: new", i)
	}
	f := newEditFixture(t, strings.Join(parts, "\n"))
	start := make(chan struct{})
	var eg errgroup.Group
	for i := range editors {
		eg.Go(func() error {
			<-start
			callCtx := chattool.WithForkToolRun(workspacesdk.WithToolCallID(ctx, uuid.New()), chattool.ForkToolRun{First: true, CalledAt: f.memory.CreatedAt})
			_, _, err := chattool.EditProjectMemory(callCtx, f.db, f.project.ID, f.project.OrganizationID, f.editor,
				chattool.MemoryEdit{Name: "deploy", Edits: []chattool.MemoryTextEdit{{Search: parts[i], Replace: &want[i]}}})
			return err
		})
	}
	close(start)
	require.NoError(t, eg.Wait())
	require.Equal(t, strings.Join(want, "\n"), f.row(ctx, t).Body)
}

// The search text of this edit is still in the body after the edit, so a
// second run would apply it twice.
func TestEditMemoryReplay(t *testing.T) {
	t.Parallel()

	const chatMessage = 7
	chatID := uuid.New()
	// run is the context of a run of the provider's call "call_1".
	run := func(ctx context.Context, f editFixture, first bool) context.Context {
		ids := chattool.ToolCallIDs(chatID, chatMessage, []fantasy.ToolCallContent{{ToolCallID: "call_1"}})
		return chattool.WithForkToolRun(workspacesdk.WithToolCallID(ctx, ids["call_1"]),
			chattool.ForkToolRun{First: first, CalledAt: f.memory.CreatedAt.Add(time.Hour)})
	}
	requireUnknown := func(t *testing.T, resp fantasy.ToolResponse) {
		t.Helper()
		require.True(t, resp.IsError)
		require.Contains(t, resp.Content, "outcome unknown")
	}

	t.Run("OwnEdit", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newEditFixture(t, "a\nc")
		first := f.edit(run(ctx, f, true), t, "a", "a b")
		require.False(t, first.IsError, first.Content)
		applied := f.row(ctx, t)
		require.Equal(t, first, f.edit(run(ctx, f, false), t, "a", "a b"), "a replay returns the first result")
		require.Equal(t, applied, f.row(ctx, t))
		require.Len(t, *f.audits, 1)
	})

	t.Run("ChangedByOther", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newEditFixture(t, "a\nc")
		called := chattool.ForkToolRun{First: true, CalledAt: f.memory.CreatedAt}
		id := uuid.New()
		require.False(t, f.edit(chattool.WithForkToolRun(workspacesdk.WithToolCallID(ctx, id), called), t, "a", "a b").IsError)
		require.False(t, f.edit(chattool.WithForkToolRun(workspacesdk.WithToolCallID(ctx, uuid.New()), called), t, "c", "d").IsError)
		called.First = false
		requireUnknown(t, f.edit(chattool.WithForkToolRun(workspacesdk.WithToolCallID(ctx, id), called), t, "a", "a b"))
		require.Equal(t, "a b\nd", f.row(ctx, t).Body)
	})

	t.Run("NotAppliedBefore", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newEditFixture(t, "a\nc")
		// The memory is older than the call, so the first run changed
		// nothing.
		require.False(t, f.edit(run(ctx, f, false), t, "a", "a b").IsError)
		require.Equal(t, "a b\nc", f.row(ctx, t).Body)
	})

	// A first run applies whatever another agent wrote a moment ago.
	t.Run("FirstRunAfterOther", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newEditFixture(t, "a\nc")
		called := chattool.ForkToolRun{First: true, CalledAt: f.memory.CreatedAt}
		require.False(t, f.edit(chattool.WithForkToolRun(workspacesdk.WithToolCallID(ctx, uuid.New()), called), t, "c", "d").IsError)
		resp := f.edit(chattool.WithForkToolRun(workspacesdk.WithToolCallID(ctx, uuid.New()), called), t, "a", "a b")
		require.False(t, resp.IsError, resp.Content)
		require.Equal(t, "a b\nd", f.row(ctx, t).Body)
	})

	// Without a unique provider ID the row cannot name the call.
	t.Run("NoCallID", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newEditFixture(t, "a\nc")
		called := chattool.ForkToolRun{First: true, CalledAt: f.memory.CreatedAt}
		require.False(t, f.edit(chattool.WithForkToolRun(ctx, called), t, "a", "a b").IsError)
		called.First = false
		requireUnknown(t, f.edit(chattool.WithForkToolRun(ctx, called), t, "a", "a b"))
		require.Equal(t, "a b\nc", f.row(ctx, t).Body)
	})

	// The same provider ID in another chat is another call.
	t.Run("OtherChat", func(t *testing.T) {
		t.Parallel()
		require.NotEqual(t, chattool.ToolCallID(uuid.New(), chatMessage, "call_1"), chattool.ToolCallID(uuid.New(), chatMessage, "call_1"))
	})

	// A later attempt starts while the first run is between its fence check
	// and its commit. The attempt waits for the first run and finds its edit.
	t.Run("AttemptAfterFence", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newEditFixture(t, "a\nc")
		ctx = workspacesdk.WithToolCallID(ctx, uuid.New())
		later := make(chan error, 1)
		replace := "a b"
		edit := chattool.MemoryEdit{Name: "deploy", Edits: []chattool.MemoryTextEdit{{Search: "a", Replace: &replace}}}
		first := chattool.ForkToolRun{First: true, CalledAt: f.memory.CreatedAt, Fence: func(context.Context, database.Store) error {
			go func() {
				_, _, err := chattool.EditProjectMemory(chattool.WithForkToolRun(ctx, chattool.ForkToolRun{CalledAt: f.memory.CreatedAt}),
					f.db, f.project.ID, f.project.OrganizationID, f.editor, edit)
				later <- err
			}()
			return nil
		}}
		_, _, err := chattool.EditProjectMemory(chattool.WithForkToolRun(ctx, first), f.db, f.project.ID, f.project.OrganizationID, f.editor, edit)
		require.NoError(t, err)
		require.NoError(t, testutil.RequireReceive(ctx, t, later))
		require.Equal(t, "a b\nc", f.row(ctx, t).Body)
	})

	t.Run("LostStep", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newEditFixture(t, "a\nc")
		lost := chattool.ForkToolRun{First: true, CalledAt: f.memory.CreatedAt, Fence: func(context.Context, database.Store) error {
			return xerrors.New("a later attempt took over")
		}}
		require.True(t, f.edit(chattool.WithForkToolRun(workspacesdk.WithToolCallID(ctx, uuid.New()), lost), t, "a", "a b").IsError)
		require.Equal(t, f.memory, f.row(ctx, t))
	})
}

// Every text names only the memory tools of the chat, and none says that
// memories cannot be edited.
func TestForkMemoryAccessTexts(t *testing.T) {
	t.Parallel()

	all := []string{chattool.SaveMemoryToolName, chattool.EditMemoryToolName, chattool.DeleteMemoryToolName, chattool.ConsolidateMemoryToolName}
	for bits := range 1 << len(all) {
		access := chattool.ForkMemoryAccess{Read: true, Save: bits&1 != 0, Edit: bits&2 != 0, Delete: bits&4 != 0, Consolidate: bits&8 != 0}
		t.Run(fmt.Sprintf("%04b", bits), func(t *testing.T) {
			t.Parallel()
			store := newMemoryStore(chattool.MaxMemories)
			tools := access.Tools(store, "platform")
			names := []string{chattool.ReadMemoryToolName}
			for i, name := range all {
				if bits&(1<<i) != 0 {
					names = append(names, name)
				}
			}
			child := access
			child.Child = true
			texts := map[string]string{"root": access.Guidance("platform"), "child": child.Guidance("platform")}
			require.Len(t, tools, len(names))
			for i, tool := range tools {
				require.Equal(t, names[i], tool.Info().Name)
				texts[tool.Info().Name] = tool.Info().Description
			}
			if access.Save {
				save := tools[1]
				full, _ := runMemoryTool(t, save, `{"name":"new","description":"d","body":"b"}`)
				require.True(t, full.IsError)
				texts["full"] = full.Content
				exists, _ := runMemoryTool(t, chattool.ForkMemoryAccess{Save: true, Edit: access.Edit, Delete: access.Delete, Consolidate: access.Consolidate}.
					Tools(&existsStore{store}, "platform")[0], `{"name":"new","description":"d","body":"b"}`)
				require.Contains(t, exists.Content, "already exists")
				texts["exists"] = exists.Content
				near, _ := runMemoryTool(t, chattool.ForkMemoryAccess{Save: true, Edit: access.Edit, Delete: access.Delete, Consolidate: access.Consolidate}.
					Tools(newMemoryStore(chattool.MemoryConsolidateThreshold), "platform")[0], `{"name":"new","description":"d","body":"b"}`)
				require.Contains(t, near.Content, "approaching the limit")
				texts["near"] = near.Content
				if access.Edit {
					require.Contains(t, exists.Content, chattool.EditMemoryToolName)
				}
			}
			for source, text := range texts {
				require.NotContains(t, text, "cannot be edited", source)
				for i, name := range all {
					if bits&(1<<i) == 0 {
						require.NotContains(t, text, name, source)
					}
				}
			}
			for i, name := range all[1:] {
				if bits&(1<<(i+1)) != 0 {
					require.Contains(t, texts["root"], name)
					require.Contains(t, texts["child"], name)
				}
			}
			readOnly := bits == 0
			require.Equal(t, readOnly, strings.Contains(texts["child"], "Memory is read-only for you"))
			creates := access.Save || access.Consolidate
			require.Equal(t, !creates, strings.Contains(texts["child"], "say so in your report to the parent agent"))
			require.Equal(t, creates, strings.Contains(texts["child"], "Other agents work on the same task"))
			require.NotContains(t, texts["root"], "parent agent")
			require.NotContains(t, texts["root"], "Other agents work")
		})
	}
	require.Empty(t, chattool.ForkMemoryAccess{Child: true}.Guidance("platform"))
}

// existsStore refuses every new memory as a duplicate.
type existsStore struct{ chattool.MemoryStore }

func (*existsStore) Insert(context.Context, chattool.MemoryInput) (int64, error) {
	return 0, chattool.ErrMemoryExists
}
