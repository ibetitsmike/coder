package chatd

import (
	"context"
	"encoding/base64"
	"fmt"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

func TestForkCLIScriptMediaNotice(t *testing.T) {
	t.Parallel()

	// An image notice tells the model how to see the image, and the
	// literal path can read its media type back.
	image := forkCLIScriptMediaNotice("image/png")
	require.Equal(t, "the tool returned image/png media, which scripts do not receive. Run the tool as a whole bash call to see it.", image)
	mediaType, ok := forkCLIScriptImageType(image)
	require.True(t, ok)
	require.Equal(t, "image/png", mediaType)

	// Other media has no way to be seen, so the notice offers none.
	audio := forkCLIScriptMediaNotice("audio/wav")
	require.Equal(t, "the tool returned audio/wav media, which scripts do not receive", audio)
	_, ok = forkCLIScriptImageType(audio)
	require.False(t, ok)
	_, ok = forkCLIScriptImageType("the input was rewritten by a hook")
	require.False(t, ok)
}

func TestForkCLIImageMedia(t *testing.T) {
	t.Parallel()

	png := testPNG(t, 4, 4)
	content := func(output fantasy.ToolResultOutputContent) []fantasy.Content {
		return []fantasy.Content{fantasy.ToolResultContent{ToolCallID: "a", Result: output}}
	}

	got := forkCLIImageMedia(content(fantasy.ToolResultOutputContentMedia{
		Data:      base64.StdEncoding.EncodeToString(png),
		MediaType: "image/png; charset=binary",
	}))
	require.NotNil(t, got)
	require.Equal(t, png, got.data)
	require.Equal(t, "image/png", got.mediaType)

	require.Nil(t, forkCLIImageMedia(content(fantasy.ToolResultOutputContentMedia{
		Data:      base64.StdEncoding.EncodeToString(png),
		MediaType: "audio/wav",
	})))
	require.Nil(t, forkCLIImageMedia(content(fantasy.ToolResultOutputContentMedia{Data: "not base64", MediaType: "image/png"})))
	require.Nil(t, forkCLIImageMedia(content(fantasy.ToolResultOutputContentMedia{MediaType: "image/png"})))
	require.Nil(t, forkCLIImageMedia(content(fantasy.ToolResultOutputContentText{Text: "ok"})))
	require.Nil(t, forkCLIImageMedia(nil))
}

func TestForkCLILiteralImage(t *testing.T) {
	t.Parallel()

	notice := forkCLIScriptMediaNotice("image/png")
	const other = "the input was rewritten by a hook"
	outcome := func(media *forkCLIImage, claimed bool) (forkCLIOutcome, []string) {
		notices := []string{other, notice}
		return forkCLIOutcome{
			Result:  forkclitool.CallResult{Status: forkclitool.CallCompleted, Notices: notices},
			media:   media,
			claimed: claimed,
		}, notices
	}

	// A valid image is shown, and the journal's notices stay as they were.
	t.Run("Shown", func(t *testing.T) {
		t.Parallel()
		image := &forkCLIImage{data: testPNG(t, 4, 4), mediaType: "image/png"}
		out, notices := outcome(image, true)
		forkCLILiteralImage(context.Background(), &out)
		require.Same(t, image, out.media)
		require.Equal(t, []string{other, "the tool returned image/png media, which is shown to you"}, out.Result.Notices)
		require.Equal(t, []string{other, notice}, notices)
	})

	// An image that fails the view_image checks is not shown, and the
	// notice says why.
	t.Run("NotShown", func(t *testing.T) {
		t.Parallel()
		out, _ := outcome(&forkCLIImage{data: []byte("not a png"), mediaType: "image/png"}, true)
		forkCLILiteralImage(context.Background(), &out)
		require.Nil(t, out.media)
		require.Len(t, out.Result.Notices, 2)
		require.Equal(t, other, out.Result.Notices[0])
		require.Contains(t, out.Result.Notices[1], "the tool returned image/png media, which is not shown: it is not a valid image/png image")
	})

	// A run that claimed the call but has no image could not read it.
	t.Run("Unreadable", func(t *testing.T) {
		t.Parallel()
		out, _ := outcome(nil, true)
		forkCLILiteralImage(context.Background(), &out)
		require.Nil(t, out.media)
		require.Equal(t, []string{other, "the tool returned image/png media, which is not shown: the image could not be read"}, out.Result.Notices)
	})

	// A replay has the journal's result, which keeps no image.
	t.Run("Replay", func(t *testing.T) {
		t.Parallel()
		out, _ := outcome(nil, false)
		forkCLILiteralImage(context.Background(), &out)
		require.Nil(t, out.media)
		require.Equal(t, []string{other, "the tool returned image/png media, which is not kept after a retry. Run the call again to see it."}, out.Result.Notices)
	})

	// An image with no image notice, such as one a secret answer wrapper
	// stripped, is not shown.
	t.Run("NoNotice", func(t *testing.T) {
		t.Parallel()
		out := forkCLIOutcome{
			Result: forkclitool.CallResult{Notices: []string{other}},
			media:  &forkCLIImage{data: testPNG(t, 4, 4), mediaType: "image/png"},
		}
		forkCLILiteralImage(context.Background(), &out)
		require.Nil(t, out.media)
		require.Equal(t, []string{other}, out.Result.Notices)
	})
}

func TestForkCLILiteralImageResponse(t *testing.T) {
	t.Parallel()

	png := testPNG(t, 4, 4)
	image := &forkCLIImage{data: png, mediaType: "image/png"}
	text := fantasy.NewTextResponse(`{"output":"ok"}`)

	require.Equal(t, text, forkCLILiteralImageResponse(text, nil))
	failed := fantasy.NewTextErrorResponse("the call failed")
	require.Equal(t, failed, forkCLILiteralImageResponse(failed, image))

	got := forkCLILiteralImageResponse(text, image)
	require.Equal(t, "image", got.Type)
	require.Equal(t, png, got.Data)
	require.Equal(t, "image/png", got.MediaType)
	require.Equal(t, `{"output":"ok"}`, got.Content)
	require.False(t, got.IsError)
}

func TestForkCLILiteralImageLimit(t *testing.T) {
	t.Parallel()

	media := func(size int, text string) fantasy.ToolResultOutputContent {
		return fantasy.ToolResultOutputContentMedia{
			Data:      base64.StdEncoding.EncodeToString(make([]byte, size)),
			MediaType: "image/png",
			Text:      text,
		}
	}
	turn := func(id string, output fantasy.ToolResultOutputContent) []fantasy.Message {
		return []fantasy.Message{
			{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.ToolCallPart{ToolCallID: id, ToolName: forkCLIBashToolName}}},
			{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{fantasy.ToolResultPart{ToolCallID: id, Output: output}}},
		}
	}
	text := func(msg fantasy.Message) (string, bool) {
		output, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](forkModelMediaOutput(msg))
		return output.Text, ok
	}

	// Bash images count with viewed images, and the oldest is dropped with
	// a note that keeps the execute result.
	t.Run("Count", func(t *testing.T) {
		t.Parallel()
		var messages []fantasy.Message
		for i := range maxViewedImagesInPrompt + 1 {
			messages = append(messages, turn(fmt.Sprint(i), media(10, fmt.Sprint("result ", i)))...)
		}
		out := limitViewedImages(messages, nil, nil)
		got, ok := text(out[1])
		require.True(t, ok)
		require.Equal(t, forkBashImageDroppedNote+"\n\nresult 0", got)
		for i := 1; i <= maxViewedImagesInPrompt; i++ {
			_, ok := text(out[2*i+1])
			require.False(t, ok, "result %d is dropped", i)
		}
	})

	// A bash image over the image limit of the model says so, without
	// the view_image advice.
	t.Run("ImageLimit", func(t *testing.T) {
		t.Parallel()
		model := routedModel("anthropic", "anthropic")
		limit, _ := viewImageSizeLimit(model)
		out := limitViewedImages(turn("a", media(limit+1, "result")), nil, &model)
		got, ok := text(out[1])
		require.True(t, ok)
		require.Equal(t, fmt.Sprintf("[image omitted: %d bytes is larger than the image limit of %d bytes for this model.]\n\nresult", limit+1, limit), got)
	})

	// A bash text result is not counted.
	t.Run("TextResult", func(t *testing.T) {
		t.Parallel()
		messages := forkModelMediaTurn("a", forkCLIBashToolName, `{"output":"ok"}`)
		out := limitViewedImages(messages, nil, nil)
		require.Same(t, &messages[0], &out[0])
	})
}
