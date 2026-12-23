package chatd

// This file is fork code for the Bash CLI (#726). A bash call whose
// `coder tool` calls stored files names them in its result, so the model
// knows what it attached. An attached image is checked once here, as the
// native attach_file checks one, and a prompt build shows it to the model
// in a message after the step's tool results.

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"unicode"

	"charm.land/fantasy"
	"github.com/google/uuid"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatfiles"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// forkCLIBashMaxName is the most runes of a file name or call ID that the
// prompt shows.
const forkCLIBashMaxName = 120

// forkCLIBashRef is a file that a call of a bash script stored. ModelMedia
// and NotShown are set for an attached raster image, as on the result of
// the native attach_file.
type forkCLIBashRef struct {
	forkclitool.Attachment
	ModelMedia bool   `json:"model_media,omitempty"`
	NotShown   string `json:"not_shown,omitempty"`
}

// forkCLIBashResult is the execute result of a bash call with the files
// its calls stored.
type forkCLIBashResult struct {
	chattool.ExecuteResult
	Attachments []forkCLIBashRef `json:"attachments,omitempty"`
}

// forkCLIBashWithRefs returns resp with refs, the files that the calls of
// one bash call stored, in the order the calls ended. The calls store at
// most forkCLIBashMaxFiles, so it names all of them. Each attached raster
// image is read with load and checked once. The files that have an ID
// become attachments of the result, so they are file parts of the
// assistant row. A response that is not an execute result gets one line
// per file and no image.
func forkCLIBashWithRefs(
	ctx context.Context,
	load func(context.Context, uuid.UUID) (database.ChatFile, error),
	resp fantasy.ToolResponse,
	refs []forkclitool.Attachment,
) fantasy.ToolResponse {
	if len(refs) == 0 {
		return resp
	}
	var metadata []chattool.AttachmentMetadata
	for _, ref := range refs {
		if ref.FileID != nil && *ref.FileID != uuid.Nil {
			metadata = append(metadata, chattool.AttachmentMetadata{FileID: *ref.FileID, MediaType: ref.MediaType, Name: ref.Name})
		}
	}

	execute, parsed := forkCLIScriptResult(resp)
	if !parsed {
		lines := make([]string, 0, len(refs))
		for _, ref := range refs {
			ref.Name = forkCLIBashSafeText(ref.Name)
			lines = append(lines, ref.Summary())
		}
		resp.Content = strings.TrimSpace(resp.Content + "\n" + strings.Join(lines, "\n"))
		return chattool.WithAttachments(resp, metadata...)
	}
	result := forkCLIBashResult{ExecuteResult: execute}
	for _, ref := range refs {
		out := forkCLIBashRef{Attachment: ref}
		if ref.State == forkclitool.AttachmentAttached && ref.FileID != nil &&
			chatfiles.IsRasterImageMediaType(chatfiles.BaseMediaType(ref.MediaType)) {
			if reason := forkAttachedImageNotShown(ctx, load, ref.FileID.String()); reason != "" {
				out.NotShown = reason
			} else {
				out.ModelMedia = true
			}
		}
		result.Attachments = append(result.Attachments, out)
	}
	data, err := json.Marshal(result)
	if err != nil {
		return resp
	}
	resp.Content = string(data)
	return chattool.WithAttachments(resp, metadata...)
}

// chatFile reads a stored chat file for the check of an attached image.
func (st *forkCLIScriptStep) chatFile(ctx context.Context, id uuid.UUID) (database.ChatFile, error) {
	return st.s.server.db.GetChatFileByID(ctx, id)
}

// forkCLIBashShownRef is an attached image of a bash result that a prompt
// build may show to the model.
type forkCLIBashShownRef struct {
	fileID uuid.UUID
	name   string
}

// forkCLIBashShownRefs returns the attached images with the marker in the
// text of a bash result.
func forkCLIBashShownRefs(text string) []forkCLIBashShownRef {
	var result struct {
		Attachments []forkCLIBashRef `json:"attachments"`
	}
	if json.Unmarshal([]byte(text), &result) != nil {
		return nil
	}
	var refs []forkCLIBashShownRef
	for _, ref := range result.Attachments {
		if ref.State != forkclitool.AttachmentAttached || !ref.ModelMedia || ref.FileID == nil || *ref.FileID == uuid.Nil {
			continue
		}
		refs = append(refs, forkCLIBashShownRef{fileID: *ref.FileID, name: ref.Name})
	}
	return refs
}

// forkCLIBashSafeText returns s without control and format characters, and
// cut to forkCLIBashMaxName runes. A file name comes from the workspace, so
// it must not start a new line or a new instruction in the prompt.
func forkCLIBashSafeText(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if n == forkCLIBashMaxName {
			_, _ = b.WriteString("...")
			break
		}
		_, _ = b.WriteRune(r)
		n++
	}
	return b.String()
}

// forkCLIBashQuoted is s made safe and in quotes.
func forkCLIBashQuoted(s string) string {
	return strconv.Quote(forkCLIBashSafeText(s))
}

// forkBashMediaKey marks a message that forkResultMedia added for the
// images of a bash call. Providers read only their own keys, so the mark
// never reaches a request. The compaction estimate reads it too.
const forkBashMediaKey = chatloop.ForkBashMediaKey

type forkBashMediaMark struct{}

func (*forkBashMediaMark) Options()                     {}
func (*forkBashMediaMark) MarshalJSON() ([]byte, error) { return []byte("{}"), nil }
func (*forkBashMediaMark) UnmarshalJSON([]byte) error   { return nil }

// forkBashMediaMessage reports whether msg is a message that forkResultMedia
// added for the images of a bash call.
func forkBashMediaMessage(msg fantasy.Message) bool {
	_, ok := msg.ProviderOptions[forkBashMediaKey]
	return ok
}
