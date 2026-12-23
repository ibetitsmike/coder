package chatd

// This file is fork code for the Bash CLI (#717, #726). On a turn with a CLI
// source, the native attach_file tool checks an attached image once, as
// view_image checks one, and marks its result for the model. Every prompt
// build turns a marked result into the image as tool result media, so the
// model sees what it attached. The prompt is rebuilt from the rows at each
// step, so the live step and a rebuilt one agree.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprovider"
	"github.com/coder/coder/v2/coderd/x/chatfiles"
	"github.com/coder/coder/v2/codersdk"
)

const (
	forkAttachFileToolName = "attach_file"
	// forkModelMediaField marks an attach_file result that a prompt build
	// may deliver to the model as the attached image.
	forkModelMediaField = "model_media"
	// forkNotShownField holds why an attached image is not shown.
	forkNotShownField = "not_shown"
	// forkModelMediaDescription is what the marked attach_file adds to its
	// description.
	forkModelMediaDescription = " An image is also shown to you in the tool result. " +
		"Only the newest attached images stay in context."
	forkAttachedFileDroppedNote = "[image no longer in context: only the newest attached images are kept. Call attach_file again to see it.]"
)

// forkModelMediaTool is the native attach_file tool of a CLI turn. A
// successful result of a raster image gets the marker when the stored image
// passes forkImageShowable, and the reason in forkNotShownField when it does
// not. Every other result stays as it is.
type forkModelMediaTool struct {
	fantasy.AgentTool
	// load reads a stored file by ID.
	load func(context.Context, uuid.UUID) (database.ChatFile, error)
}

func (t forkModelMediaTool) Info() fantasy.ToolInfo {
	info := t.AgentTool.Info()
	info.Description += forkModelMediaDescription
	return info
}

func (t forkModelMediaTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	resp, err := t.AgentTool.Run(ctx, call)
	if err != nil || resp.IsError || (resp.Type != "" && resp.Type != "text") {
		return resp, err
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(resp.Content), &fields) != nil || string(fields["ok"]) != "true" {
		return resp, nil
	}
	var result struct {
		FileID    string `json:"file_id"`
		MediaType string `json:"media_type"`
	}
	if json.Unmarshal([]byte(resp.Content), &result) != nil ||
		!chatfiles.IsRasterImageMediaType(chatfiles.BaseMediaType(result.MediaType)) {
		return resp, nil
	}
	if reason := forkAttachedImageNotShown(ctx, t.load, result.FileID); reason != "" {
		fields[forkNotShownField], err = json.Marshal(reason)
		if err != nil {
			return resp, nil
		}
	} else {
		fields[forkModelMediaField] = json.RawMessage("true")
	}
	content, err := json.Marshal(fields)
	if err != nil {
		return resp, nil
	}
	resp.Content = string(content)
	return resp, nil
}

// forkAttachedImageNotShown reads the attached file with load and returns
// why it is not shown, or "" when it is shown.
func forkAttachedImageNotShown(ctx context.Context, load func(context.Context, uuid.UUID) (database.ChatFile, error), fileID string) string {
	id, err := uuid.Parse(fileID)
	if err != nil || load == nil {
		return "the attached image could not be read"
	}
	file, err := load(ctx, id)
	if err != nil {
		return "the attached image could not be read"
	}
	if err := forkImageShowable(ctx, file.Data, chatfiles.BaseMediaType(file.Mimetype)); err != nil {
		if ctx.Err() != nil {
			return "the attached image could not be read"
		}
		return err.Error()
	}
	return ""
}

// forkWithModelMediaTool returns the tools of env with the native
// attach_file wrapped as forkModelMediaTool, which reads files with load.
// An MCP or dynamic tool of the same name is not native and stays as it is.
func forkWithModelMediaTool(env turnEnvironment, load func(context.Context, uuid.UUID) (database.ChatFile, error)) []fantasy.AgentTool {
	tools := slices.Clone(env.Tools)
	for i, tool := range tools {
		if tool.Info().Name != forkAttachFileToolName {
			continue
		}
		one := env
		one.Tools, one.ActiveTools, one.ProviderTools = []fantasy.AgentTool{tool}, nil, nil
		catalog := buildForkCLICatalog(one, nil)
		if len(catalog.Entries) == 1 && catalog.Entries[0].Disposition == forkCLINative {
			tools[i] = forkModelMediaTool{AgentTool: tool, load: load}
		}
	}
	return tools
}

// forkAttachedFile is a marked attach_file result of a prompt, or a marked
// image of a bash result. For a bash image, i is the index of the message
// of the result, order is the place of the call in the prompt and name is
// the file name in the result.
type forkAttachedFile struct {
	i, j   int
	result fantasy.ToolResultPart
	text   string
	fileID uuid.UUID
	bash   bool
	order  int
	name   string
}

// forkResultMedia returns prompt with each marked attach_file result as the
// attached image in tool result media, with the result JSON as its text.
// rows are the rows the prompt was built from. A marked result counts only
// when only the server wrote its row, so the text of a result that a client
// posted is left as it is. A result is delivered only when its file is a
// file part of an assistant row, linked to the chat, of the chat's owner
// and organization, of a type view_image returns, of a type
// the model accepts and within the image size limit of the model. The model
// can change between turns, so those checks run on every build. The image
// itself was checked when it was attached, so a build decodes nothing. It
// keeps the newest maxViewedImagesInPrompt of them that fit
// maxViewedImageBytesInPrompt together and loads the bytes of those only.
// Every other marked result keeps its text with a note in front. The marked
// images of bash results share those checks and that budget. Their bash
// results stay as they are, and each image goes in one user message after
// the tool messages of its step, in the order of the bash calls, with a
// line that says Coder added it. That message has the forkBashMediaKey
// mark and exists only in the prompt. On a query error it returns prompt as
// it is. It copies the messages it changes.
func (p *Server) forkResultMedia(
	ctx context.Context,
	logger slog.Logger,
	chat database.Chat,
	rows []database.ChatMessage,
	prompt []fantasy.Message,
	model chatprovider.Model,
) []fantasy.Message {
	var candidates []forkAttachedFile
	callTools := map[string]string{}
	callOrder := map[string]int{}
	for i, msg := range prompt {
		for j, part := range msg.Content {
			if call, ok := toolCallPartOf(part); ok {
				callTools[call.ToolCallID] = call.ToolName
				callOrder[call.ToolCallID] = len(callOrder)
				continue
			}
			result, ok := toolResultPartOf(part)
			if !ok {
				continue
			}
			tool := callTools[result.ToolCallID]
			if tool != forkAttachFileToolName && tool != forkCLIBashToolName {
				continue
			}
			output, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](result.Output)
			if !ok {
				continue
			}
			if tool == forkCLIBashToolName {
				for _, ref := range forkCLIBashShownRefs(output.Text) {
					candidates = append(candidates, forkAttachedFile{
						i: i, j: j, result: result, fileID: ref.fileID,
						bash: true, order: callOrder[result.ToolCallID], name: ref.name,
					})
				}
				continue
			}
			if fileID, ok := forkMarkedAttachment(output.Text); ok {
				candidates = append(candidates, forkAttachedFile{i: i, j: j, result: result, text: output.Text, fileID: fileID})
			}
		}
	}
	if len(candidates) == 0 {
		return prompt
	}
	server := forkServerToolResults(rows)
	candidates = slices.DeleteFunc(candidates, func(c forkAttachedFile) bool {
		return !server[chatprompt.ForkToolCallID(c.result.ToolCallID)]
	})
	if len(candidates) == 0 {
		return prompt
	}

	attached := forkAssistantFileIDs(rows)
	notes := make([]string, len(candidates))
	linked := false
	for k, c := range candidates {
		if attached[c.fileID] {
			linked = true
		} else {
			notes[k] = "[file not shown: it is not an attachment of this chat.]"
		}
	}
	var metadata map[uuid.UUID]database.GetChatFileMetadataByChatIDRow
	if linked {
		files, err := p.db.GetChatFileMetadataByChatID(ctx, chat.ID)
		if err != nil {
			logger.Warn(ctx, "load attached file metadata for the prompt", slog.Error(err))
			return prompt
		}
		metadata = make(map[uuid.UUID]database.GetChatFileMetadataByChatIDRow, len(files))
		for _, file := range files {
			metadata[file.ID] = file
		}
	}

	imageLimit, _ := viewImageSizeLimit(model)
	kept, keptBytes := 0, 0
	var load []uuid.UUID
	for k := len(candidates) - 1; k >= 0; k-- {
		if notes[k] != "" {
			continue
		}
		file, ok := metadata[candidates[k].fileID]
		switch {
		case !ok:
			notes[k] = "[file not shown: the attached file no longer exists.]"
		case file.OwnerID != chat.OwnerID || file.OrganizationID != chat.OrganizationID:
			notes[k] = "[file not shown: it is not an attachment of this chat.]"
		case !slices.Contains(viewImageMediaTypes, chatfiles.BaseMediaType(file.Mimetype)):
			notes[k] = "[file not shown: only PNG, JPEG, GIF and WebP images are shown.]"
		case !model.AcceptsFilePartMediaType(file.Mimetype):
			notes[k] = fmt.Sprintf("[file not shown: this model does not accept %s files.]", file.Mimetype)
		case file.SizeBytes > int64(imageLimit):
			notes[k] = fmt.Sprintf("[file not shown: %d bytes is larger than the limit of %d bytes for this model.]", file.SizeBytes, imageLimit)
		case kept < maxViewedImagesInPrompt && int64(keptBytes)+file.SizeBytes <= maxViewedImageBytesInPrompt:
			kept++
			keptBytes += int(file.SizeBytes)
			if !slices.Contains(load, file.ID) {
				load = append(load, file.ID)
			}
		default:
			notes[k] = forkAttachedFileDroppedNote
		}
	}
	data := map[uuid.UUID]database.ChatFile{}
	if len(load) > 0 {
		files, err := p.db.GetChatFilesByIDs(ctx, load)
		if err != nil {
			logger.Warn(ctx, "load attached files for the prompt", slog.Error(err))
			return prompt
		}
		for _, file := range files {
			data[file.ID] = file
		}
	}

	out := slices.Clone(prompt)
	cloned := map[int]bool{}
	var bash []forkBashImage
	for k, c := range candidates {
		if c.bash {
			bash = append(bash, forkBashImage{c: c, note: notes[k], file: data[c.fileID], meta: metadata[c.fileID]})
			continue
		}
		result := c.result
		file, ok := data[c.fileID]
		if ok && notes[k] == "" {
			result.Output = fantasy.ToolResultOutputContentMedia{
				Data:      base64.StdEncoding.EncodeToString(file.Data),
				MediaType: file.Mimetype,
				Text:      c.text,
				Filename:  file.Name,
			}
		} else {
			note := notes[k]
			if note == "" {
				note = "[file not shown: the attached file no longer exists.]"
			}
			result.Output = fantasy.ToolResultOutputContentText{Text: note + "\n\n" + c.text}
		}
		if !cloned[c.i] {
			out[c.i].Content = slices.Clone(prompt[c.i].Content)
			cloned[c.i] = true
		}
		out[c.i].Content[c.j] = result
	}
	return forkWithBashMedia(out, bash)
}

// forkBashImage is a marked image of a bash result with what a prompt
// build found for it. note is why it is not shown, and file has the bytes
// when it is shown.
type forkBashImage struct {
	c    forkAttachedFile
	note string
	file database.ChatFile
	meta database.GetChatFileMetadataByChatIDRow
}

// forkWithBashMedia returns prompt with the images of bash results. The
// images of one step go in one user message after the tool messages of the
// step, grouped by bash call in call order. The same images give the same
// message on every build, so the prompt cache prefix stays valid.
func forkWithBashMedia(prompt []fantasy.Message, images []forkBashImage) []fantasy.Message {
	if len(images) == 0 {
		return prompt
	}
	after := func(i int) int {
		for i+1 < len(prompt) && prompt[i+1].Role == fantasy.MessageRoleTool {
			i++
		}
		return i + 1
	}
	// Images are in prompt order, so a stable sort by step and call keeps
	// the order of the images of one call.
	slices.SortStableFunc(images, func(a, b forkBashImage) int {
		if d := after(a.c.i) - after(b.c.i); d != 0 {
			return d
		}
		return a.c.order - b.c.order
	})
	inserts := map[int][]fantasy.MessagePart{}
	for k, img := range images {
		at := after(img.c.i)
		if k == 0 || after(images[k-1].c.i) != at || images[k-1].c.result.ToolCallID != img.c.result.ToolCallID {
			inserts[at] = append(inserts[at], fantasy.TextPart{Text: fmt.Sprintf(
				"[Images attached by bash call %s. Added by Coder, not by the user.]",
				forkCLIBashQuoted(img.c.result.ToolCallID))})
		}
		name, mediaType := img.c.name, ""
		if img.meta.ID != uuid.Nil {
			name, mediaType = img.meta.Name, img.meta.Mimetype
		}
		line := fmt.Sprintf("%s (file %s)", forkCLIBashQuoted(name), img.c.fileID)
		if mediaType != "" {
			line = fmt.Sprintf("%s (%s, file %s)", forkCLIBashQuoted(name), forkCLIBashSafeText(mediaType), img.c.fileID)
		}
		inserts[at] = append(inserts[at], fantasy.TextPart{Text: line})
		if img.note == "" && img.file.ID != uuid.Nil {
			inserts[at] = append(inserts[at], fantasy.FilePart{
				Filename:  forkCLIBashSafeText(img.file.Name),
				Data:      img.file.Data,
				MediaType: img.file.Mimetype,
			})
			continue
		}
		note := img.note
		if note == "" {
			note = "[file not shown: the attached file no longer exists.]"
		}
		inserts[at] = append(inserts[at], fantasy.TextPart{Text: note})
	}
	out := make([]fantasy.Message, 0, len(prompt)+len(inserts))
	for i := 0; i <= len(prompt); i++ {
		if parts, ok := inserts[i]; ok {
			out = append(out, fantasy.Message{
				Role:            fantasy.MessageRoleUser,
				Content:         parts,
				ProviderOptions: fantasy.ProviderOptions{forkBashMediaKey: &forkBashMediaMark{}},
			})
		}
		if i < len(prompt) {
			out = append(out, prompt[i])
		}
	}
	return out
}

// forkMarkedAttachment returns the file ID of an attach_file result text
// that is a successful result with the marker.
func forkMarkedAttachment(text string) (uuid.UUID, bool) {
	var result struct {
		OK         bool   `json:"ok"`
		ModelMedia bool   `json:"model_media"`
		FileID     string `json:"file_id"`
	}
	if json.Unmarshal([]byte(text), &result) != nil || !result.OK || !result.ModelMedia {
		return uuid.Nil, false
	}
	fileID, err := uuid.Parse(result.FileID)
	if err != nil {
		return uuid.Nil, false
	}
	return fileID, true
}

// forkServerToolResults returns the prompt tool call IDs of the results in
// rows that only the server wrote. A client posts the result of a dynamic
// tool and of a client call, and that row has CreatedBy. A dynamic tool can
// have the name bash or attach_file, so its text can look like a result the
// server checked.
func forkServerToolResults(rows []database.ChatMessage) map[string]bool {
	ids := map[string]bool{}
	for _, row := range rows {
		if row.Role != database.ChatMessageRoleTool {
			continue
		}
		parts, err := chatprompt.ParseContent(row)
		if err != nil {
			continue
		}
		for _, part := range parts {
			if part.Type != codersdk.ChatMessagePartTypeToolResult {
				continue
			}
			id := chatprompt.ForkToolCallID(part.ToolCallID)
			if row.CreatedBy.Valid {
				ids[id] = false
			} else if _, seen := ids[id]; !seen {
				ids[id] = true
			}
		}
	}
	return ids
}

// forkAssistantFileIDs returns the file IDs of the file parts of the
// assistant rows that the model sees.
func forkAssistantFileIDs(rows []database.ChatMessage) map[uuid.UUID]bool {
	ids := map[uuid.UUID]bool{}
	for _, row := range rows {
		if row.Role != database.ChatMessageRoleAssistant ||
			(row.Visibility != "" && row.Visibility != database.ChatMessageVisibilityModel && row.Visibility != database.ChatMessageVisibilityBoth) {
			continue
		}
		parts, err := chatprompt.ParseContent(row)
		if err != nil {
			continue
		}
		for _, part := range parts {
			if part.Type == codersdk.ChatMessagePartTypeFile && part.FileID.Valid {
				ids[part.FileID.UUID] = true
			}
		}
	}
	return ids
}

// forkImageShowable checks an attached image as view_image checks an image
// before it returns one, so a stored image the provider rejects does not fail
// every later request: a type view_image returns, an intact structure, at
// most viewImageMaxDimension pixels per side and viewImageMaxPixels in total,
// pixels that decode, and a still GIF or WebP.
func forkImageShowable(ctx context.Context, data []byte, mediaType string) error {
	if !slices.Contains(viewImageMediaTypes, mediaType) {
		return xerrors.Errorf("it is %s, and only PNG, JPEG, GIF and WebP images are shown", mediaType)
	}
	width, height, err := imageDimensions(data, mediaType)
	if err == nil {
		err = imageComplete(data, mediaType)
	}
	if err == nil && (width > viewImageMaxDimension || height > viewImageMaxDimension || width*height > viewImageMaxPixels) {
		return xerrors.Errorf("it is %dx%d pixels, and images are shown with at most %d pixels per side and %d pixels in total",
			width, height, viewImageMaxDimension, viewImageMaxPixels)
	}
	if err == nil {
		err = imageDecodes(ctx, data, mediaType)
	}
	animated := false
	if err == nil && mediaType == "image/gif" {
		var frames int
		frames, err = gifFrames(data)
		animated = frames > 1
	}
	if err == nil && mediaType == "image/webp" {
		animated, err = webpAnimated(data)
	}
	switch {
	case err != nil:
		return xerrors.Errorf("it is not a valid %s image: %w", mediaType, err)
	case animated:
		return xerrors.Errorf("it is an animated %s image, and only still images are shown", mediaType)
	}
	return nil
}
