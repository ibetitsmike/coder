package chattool

// This file is fork code of the fork-child-memory experiment: the
// edit_memory tool, and the texts that tell a chat which memory tools it has.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

// EditMemoryToolName is the tool that changes parts of a memory.
const EditMemoryToolName = "edit_memory"

// errMemoryEditUnknown is the result of a replayed edit when the memory
// changed after the call was made and the change does not name the call. The
// first run may have applied the edit before that change.
var errMemoryEditUnknown = xerrors.New("edit_memory outcome unknown: an earlier run of this call may have applied the edit, and the memory has changed since, so the edit was not applied again")

// forkMemoryClockSlack covers a change whose transaction began shortly
// before the call was made and committed after it.
const forkMemoryClockSlack = time.Minute

// MemoryTextEdit replaces one text in the body of a memory.
type MemoryTextEdit struct {
	Search string `json:"search" description:"Text to replace. It must occur exactly once in the body, as the edits before this one leave it."`
	// Replace is a pointer so a call that forgot it does not delete Search.
	Replace *string `json:"replace" description:"Text to put in its place. An empty string deletes the searched text."`
}

// MemoryEdit is a change to one memory. An empty Description keeps the old
// one.
type MemoryEdit struct {
	Name        string
	Description string
	Edits       []MemoryTextEdit
}

// forkMemoryEditError is an edit that cannot apply. The model reads it.
type forkMemoryEditError string

func (e forkMemoryEditError) Error() string { return string(e) }

// ForkToolRun says which run of its tool call a context belongs to.
type ForkToolRun struct {
	// First is set when no run of the call came before. The generation loop
	// knows it from the persisted attempt counter, so it holds across
	// workers and restarts.
	First bool
	// CalledAt is when the assistant message with the call was stored, by
	// the clock of the database.
	CalledAt time.Time
	// Fence fails when a later attempt took over the step. It reads through
	// tx.
	Fence func(ctx context.Context, tx database.Store) error
}

type forkToolRunKey struct{}

// WithForkToolRun puts run on the context of the tools of a step.
func WithForkToolRun(ctx context.Context, run ForkToolRun) context.Context {
	return context.WithValue(ctx, forkToolRunKey{}, run)
}

// ForkMemoryEditor is a MemoryStore that can change a memory.
type ForkMemoryEditor interface {
	Edit(ctx context.Context, edit MemoryEdit) error
}

// EditProjectMemory changes one memory. It reads the row, applies the edit
// and replaces the row in one transaction behind the lock of the project, so
// edits of different parts that run at the same time all survive. The new
// row gets a new ID, and its creator and creation time are those of the edit.
//
// A replay must not apply an edit twice. The new row takes the tool call ID
// as its ID. That ID is derived from the chat, the assistant message and the
// provider's call ID, so it is unique across chats. The row is then told
// apart like this:
//
//   - On the first run of a call (ForkToolRun.First), whatever the row holds
//     was there before this edit, such as the edit of another agent a moment
//     ago. The edit applies.
//   - On a later run, a row with the ID of this call is the result of the
//     first run. The edit is done.
//   - On a later run, another row that is newer than the call may have
//     replaced the result of the first run. The edit does not apply and its
//     outcome is unknown.
//   - On a later run, a row that is older than the call shows that the first
//     run changed nothing. The edit applies.
//
// A call without a unique provider ID has no tool call ID. Its first run
// applies, and a replay of an applied edit is always the unknown case.
// old and updated are zero when the edit was already done.
func EditProjectMemory(ctx context.Context, db database.Store, projectID, organizationID, editorID uuid.UUID, edit MemoryEdit) (old, updated database.ChatProjectMemory, err error) {
	callID, hasCallID := workspacesdk.ToolCallIDFromContext(ctx)
	run, hasRun := ctx.Value(forkToolRunKey{}).(ForkToolRun)
	_, err = writeProjectMemories(ctx, db, projectID, func(tx database.Store) error {
		old, updated = database.ChatProjectMemory{}, database.ChatProjectMemory{}
		if run.Fence != nil {
			// A run that lost its step could apply the edit after the later
			// attempt and another agent changed the memory. The check needs
			// no lock on the chat: this transaction already holds the lock
			// of the project, so a later attempt that starts after the check
			// edits after this commit, and finds the ID of the call.
			if err := run.Fence(ctx, tx); err != nil {
				return xerrors.Errorf("check tool run: %w", err)
			}
		}
		row, err := tx.GetChatProjectMemoryByName(ctx, database.GetChatProjectMemoryByNameParams{ProjectID: projectID, Name: edit.Name})
		if errors.Is(err, sql.ErrNoRows) {
			return ErrMemoryNotFound
		}
		if err != nil {
			return xerrors.Errorf("get memory: %w", err)
		}
		current := row.ChatProjectMemory
		if !run.First {
			if hasCallID && current.ID == callID {
				return nil
			}
			if hasRun && current.CreatedAt.After(run.CalledAt.Add(-forkMemoryClockSlack)) {
				return errMemoryEditUnknown
			}
		}
		input, err := applyMemoryEdit(current, edit)
		if err != nil {
			return err
		}
		if old, err = deleteProjectMemory(ctx, tx, projectID, edit.Name); err != nil {
			return err
		}
		updated, err = insertProjectMemoryTx(ctx, tx, database.InsertChatProjectMemoryParams{
			ID: uuid.NullUUID{UUID: callID, Valid: hasCallID}, ProjectID: projectID, OrganizationID: organizationID,
			Name: input.Name, Description: input.Description, Body: input.Body, CreatedBy: editorID,
		})
		return err
	})
	if err != nil {
		return database.ChatProjectMemory{}, database.ChatProjectMemory{}, err
	}
	return old, updated, nil
}

// applyMemoryEdit returns the memory after edit, with the normalizing and
// the limits of a save.
func applyMemoryEdit(memory database.ChatProjectMemory, edit MemoryEdit) (MemoryInput, error) {
	body := memory.Body
	for i, e := range edit.Edits {
		fail := func(reason string) (MemoryInput, error) {
			return MemoryInput{}, forkMemoryEditError(fmt.Sprintf("edit %d of %d: %s", i+1, len(edit.Edits), reason))
		}
		if e.Search == "" {
			return fail("search is empty")
		}
		if e.Replace == nil {
			return fail("replace is missing; use an empty string to delete the searched text")
		}
		at := strings.Index(body, e.Search)
		if at < 0 {
			return fail("the search text is not in the body, as the edits before it leave it; read the memory again")
		}
		// Matches may overlap, so the next search starts one byte later.
		if strings.Contains(body[at+1:], e.Search) {
			return fail("the search text occurs more than once; add text around it to make it unique")
		}
		body = body[:at] + *e.Replace + body[at+len(e.Search):]
	}
	description := memory.Description
	if edit.Description != "" {
		description = edit.Description
	}
	input, err := NormalizeMemoryInput(memory.Name, description, body)
	if err != nil {
		return MemoryInput{}, forkMemoryEditError(err.Error())
	}
	if input.Description == memory.Description && input.Body == memory.Body {
		return MemoryInput{}, forkMemoryEditError("the memory already has this description and body")
	}
	return input, nil
}

// Edit implements ForkMemoryEditor.
func (s projectMemoryStore) Edit(ctx context.Context, edit MemoryEdit) error {
	old, updated, err := EditProjectMemory(ctx, s.db, s.projectID, s.organizationID, s.ownerID, edit)
	if err != nil {
		return err
	}
	if updated.ID != uuid.Nil {
		s.auditChange(ctx, database.AuditActionWrite, old, updated)
	}
	return nil
}

type editMemoryArgs struct {
	Name        string           `json:"name" description:"The name of the memory to change."`
	Description string           `json:"description,omitempty" description:"New one-line summary for the memory index. Leave it out to keep the old one."`
	Edits       []MemoryTextEdit `json:"edits,omitempty" description:"Changes to the body, applied in order. Leave it out to change only the description."`
}

// forkEditMemoryTool runs the edits of a step in call order after the other
// calls, so a step can save a memory and edit it.
type forkEditMemoryTool struct {
	fantasy.AgentTool
}

func (forkEditMemoryTool) SerialToolCalls() bool { return true }

// EditMemory returns a tool that changes the description or parts of the
// body of a memory.
func EditMemory(store MemoryStore, projectName string) fantasy.AgentTool {
	return forkEditMemoryTool{fantasy.NewAgentTool(EditMemoryToolName, "Change the description or parts of the body of a memory. "+memoryIntro(projectName)+
		" Read the memory first. Every edit replaces a text that occurs exactly once in the body. Either every change applies or none does, and changes that other chats make to other parts stay.", func(ctx context.Context, args editMemoryArgs, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
		editor, ok := store.(ForkMemoryEditor)
		if !ok {
			return fantasy.NewTextErrorResponse("memory store is not configured"), nil
		}
		name, err := NormalizeMemoryName(args.Name)
		if err != nil {
			return fantasy.NewTextErrorResponse(err.Error()), nil
		}
		description := strings.TrimSpace(args.Description)
		if description == "" && len(args.Edits) == 0 {
			return fantasy.NewTextErrorResponse("give a new description, edits, or both"), nil
		}
		err = editor.Edit(ctx, MemoryEdit{Name: name, Description: description, Edits: args.Edits})
		var editErr forkMemoryEditError
		switch {
		case errors.As(err, &editErr):
			return fantasy.NewTextErrorResponse(editErr.Error() + ". No changes were applied"), nil
		case errors.Is(err, ErrMemoryNotFound):
			return fantasy.NewTextErrorResponse("memory was not found"), nil
		case errors.Is(err, errMemoryEditUnknown):
			return fantasy.NewTextErrorResponse(err.Error() + ". Read the memory before you try again"), nil
		case err != nil:
			// The commit may have gone through before the error.
			return fantasy.NewTextErrorResponse("failed to edit memory; read it before you try again"), nil
		}
		return toolResponse(map[string]any{"edited": name}), nil
	})}
}

// ForkMemoryAccess says which memory tools a chat has. The texts of a chat
// name only those.
type ForkMemoryAccess struct {
	Read, Save, Edit, Delete, Consolidate bool
	// Child is set for a chat that reports to a parent agent.
	Child bool
}

// Writes reports whether the chat can change memories.
func (a ForkMemoryAccess) Writes() bool {
	return a.Save || a.Edit || a.Delete || a.Consolidate
}

// Tools returns the tools of a, in a fixed order.
func (a ForkMemoryAccess) Tools(store MemoryStore, projectName string) []fantasy.AgentTool {
	var tools []fantasy.AgentTool
	if a.Read {
		tools = append(tools, ReadMemory(store))
	}
	if a.Save {
		tools = append(tools, SaveMemory(store, projectName, a))
	}
	if a.Edit {
		tools = append(tools, EditMemory(store, projectName))
	}
	if a.Delete {
		tools = append(tools, DeleteMemory(store, projectName))
	}
	if a.Consolidate {
		tools = append(tools, ConsolidateMemory(store, projectName))
	}
	return tools
}

const (
	// forkMemoryImmutable ends the upstream guidance. It is wrong for a chat
	// with edit_memory.
	forkMemoryImmutable = " Memories cannot be edited: replace one that no longer holds with consolidate_memory, or delete it."

	forkMemoryIndexGuidance = "The memory index is in the conversation: a <project-memory-index> message lists every saved memory, and <project-memory-index-update> messages at the start of later turns list what changed. " +
		"When a question might be answered by a memory in the index, call read_memory before answering. " +
		"Memories may be stale or wrong; verify before relying on one."
)

// Guidance is the memory block of the system prompt. It depends only on a
// and the project name, so it is the same on every turn until the mode or
// the tool policy of the chat changes.
func (a ForkMemoryAccess) Guidance(projectName string) string {
	if !a.Read {
		return ""
	}
	report := "tell the user"
	if a.Child {
		report = "say so in your report to the parent agent"
	}
	var b strings.Builder
	_, _ = b.WriteString("<memory>\n" + memoryIntro(projectName) + "\n")
	creates := a.Save || a.Consolidate
	switch {
	case creates:
		_, _ = b.WriteString(strings.TrimSuffix(memoryGuidance, forkMemoryImmutable))
	case a.Writes():
		_, _ = b.WriteString("You cannot save new memories. If you learn something worth saving, " + report + ". " + forkMemoryIndexGuidance)
	default:
		_, _ = b.WriteString("Memory is read-only for you: you cannot save, change, or delete memories. If you learn something worth saving, " + report + ". " + forkMemoryIndexGuidance)
	}
	if a.Edit {
		_, _ = b.WriteString(" Change parts of a memory with " + EditMemoryToolName + ".")
	}
	if a.Consolidate {
		_, _ = b.WriteString(" Merge or rewrite memories with " + ConsolidateMemoryToolName + ".")
	}
	if a.Delete {
		_, _ = b.WriteString(" Delete a memory that no longer holds with " + DeleteMemoryToolName + ".")
	}
	if a.Child && creates {
		_, _ = b.WriteString("\nOther agents work on the same task and write memories at the same time. Check the index before you save. ")
		switch {
		case a.Edit:
			_, _ = b.WriteString("If a memory on the same topic exists, edit it instead of adding a second one. ")
		case a.Consolidate:
			_, _ = b.WriteString("If a memory on the same topic exists, replace it instead of adding a second one. ")
		default:
			_, _ = b.WriteString("If a memory on the same topic exists, do not add a second one. ")
		}
		_, _ = b.WriteString("Save only durable facts. The progress and the results of your task belong in your report to the parent agent, not in memory.")
	}
	_, _ = b.WriteString("\n</memory>")
	return b.String()
}

// forkMemoryText returns text, unless the chat has a fork memory access:
// then it returns what forkText makes of it.
func forkMemoryText(fork []ForkMemoryAccess, text string, forkText func(a ForkMemoryAccess) string) string {
	if len(fork) == 0 {
		return text
	}
	return forkText(fork[0])
}

// forkSaveDescription ends the description of save_memory.
func forkSaveDescription(a ForkMemoryAccess) string {
	switch {
	case a.Edit && a.Consolidate:
		return " To change a memory that exists, use " + EditMemoryToolName + "; to merge or rewrite memories, use " + ConsolidateMemoryToolName + "."
	case a.Edit:
		return " To change a memory that exists, use " + EditMemoryToolName + "."
	case a.Consolidate:
		return " To change a memory that exists, replace it with " + ConsolidateMemoryToolName + "."
	}
	return ""
}

// forkMemoryExists is the error of a save whose name is taken. replace is
// the upstream error, which names consolidate_memory.
func forkMemoryExists(name, replace string) func(a ForkMemoryAccess) string {
	return func(a ForkMemoryAccess) string {
		switch {
		case a.Edit:
			return fmt.Sprintf("a memory named %q already exists; read it, then change it with %s", name, EditMemoryToolName)
		case a.Consolidate:
			return replace
		}
		return fmt.Sprintf("a memory named %q already exists, and you have no tool to change it; read it", name)
	}
}

// forkMemoryFull is the error of a save at the limit, and the warning near
// it. consolidate is the upstream text, which names consolidate_memory.
func forkMemoryFull(state, consolidate string) func(a ForkMemoryAccess) string {
	return func(a ForkMemoryAccess) string {
		switch {
		case a.Consolidate:
			return consolidate
		case a.Delete:
			return state + "; delete stale, wrong, or superseded memories with " + DeleteMemoryToolName
		}
		return state + ", and you have no tool to make room"
	}
}
