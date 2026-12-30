package chatd

// This file is fork code for the Bash CLI (#726). A script never gets the
// image a tool returns. A literal server call, a bash call that is one
// `coder tool` call, gives the model the image as the media of the bash
// result, as a native call of the tool does. The chat stores no file for it.

import (
	"context"
	"encoding/base64"
	"slices"
	"strings"

	"charm.land/fantasy"

	"github.com/coder/coder/v2/coderd/x/chatfiles"
)

const (
	forkCLIMediaNoticePrefix = "the tool returned "
	// forkCLIScriptImageSuffix ends the notice of an image that a script
	// call got. The journal keeps it, so a replay of a literal call finds
	// it and knows the call returned an image.
	forkCLIScriptImageSuffix = " media, which scripts do not receive. Run the tool as a whole bash call to see it."
	// forkBashImageDroppedNote replaces the image of a bash result that
	// limitPromptImages drops from the prompt.
	forkBashImageDroppedNote = "[image no longer in context: only the newest images are kept. Run the bash call again to see it.]"
)

// forkCLIImage is an image that a tool returned, decoded.
type forkCLIImage struct {
	data      []byte
	mediaType string
}

// forkCLIScriptMediaNotice is the notice of a call that returned media,
// which a script does not get.
func forkCLIScriptMediaNotice(mediaType string) string {
	if slices.Contains(viewImageMediaTypes, chatfiles.BaseMediaType(mediaType)) {
		return forkCLIMediaNoticePrefix + mediaType + forkCLIScriptImageSuffix
	}
	return forkCLIMediaNoticePrefix + mediaType + " media, which scripts do not receive"
}

// forkCLIScriptImageType returns the media type that a notice of
// forkCLIScriptMediaNotice names, when the notice is the one of an image.
func forkCLIScriptImageType(notice string) (string, bool) {
	rest, ok := strings.CutPrefix(notice, forkCLIMediaNoticePrefix)
	if !ok {
		return "", false
	}
	return strings.CutSuffix(rest, forkCLIScriptImageSuffix)
}

// forkCLIImageMedia returns the image in the tool result of content, or nil.
func forkCLIImageMedia(content []fantasy.Content) *forkCLIImage {
	for _, block := range content {
		result, ok := fantasy.AsContentType[fantasy.ToolResultContent](block)
		if !ok {
			continue
		}
		media, ok := result.Result.(fantasy.ToolResultOutputContentMedia)
		if !ok || !slices.Contains(viewImageMediaTypes, chatfiles.BaseMediaType(media.MediaType)) {
			return nil
		}
		data, err := base64.StdEncoding.DecodeString(media.Data)
		if err != nil || len(data) == 0 {
			return nil
		}
		return &forkCLIImage{data: data, mediaType: chatfiles.BaseMediaType(media.MediaType)}
	}
	return nil
}

// forkCLILiteralImage decides whether the model sees the image of a literal
// server call, and says so in the notice of the call. The image gets the
// full view_image check. A replay has no image, because the journal does
// not keep it, so the notice tells the model to run the call again.
func forkCLILiteralImage(ctx context.Context, out *forkCLIOutcome) {
	image := out.media
	out.media = nil
	out.Result.Notices = slices.Clone(out.Result.Notices)
	for i, notice := range out.Result.Notices {
		mediaType, ok := forkCLIScriptImageType(notice)
		if !ok {
			continue
		}
		prefix := forkCLIMediaNoticePrefix + mediaType + " media, which "
		switch {
		case image != nil:
			if err := forkImageShowable(ctx, image.data, image.mediaType); err != nil {
				reason := err.Error()
				if ctx.Err() != nil {
					reason = "the image could not be read"
				}
				out.Result.Notices[i] = prefix + "is not shown: " + reason
				continue
			}
			out.Result.Notices[i] = prefix + "is shown to you"
			out.media = image
		case out.claimed:
			out.Result.Notices[i] = prefix + "is not shown: the image could not be read"
		default:
			out.Result.Notices[i] = prefix + "is not kept after a retry. Run the call again to see it."
		}
	}
}

// forkCLILiteralImageResponse returns resp, the bash result of a literal
// server call, with image as its media. The text of the result stays the
// execute result.
func forkCLILiteralImageResponse(resp fantasy.ToolResponse, image *forkCLIImage) fantasy.ToolResponse {
	if image == nil || resp.IsError {
		return resp
	}
	media := fantasy.NewImageResponse(image.data, image.mediaType)
	media.Content = resp.Content
	return media
}
