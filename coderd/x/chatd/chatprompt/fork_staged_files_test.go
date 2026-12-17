package chatprompt_test

import (
	"context"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
)

func TestForkStagedFilePrompt(t *testing.T) {
	t.Parallel()

	fileID := uuid.New()
	name := "secret-report-name.bin"
	for _, tc := range []struct {
		name  string
		parts []codersdk.ChatMessagePart
		want  []string
	}{
		{
			name:  "staged_only",
			parts: []codersdk.ChatMessagePart{codersdk.ChatMessageForkStagedFile(fileID, name)},
			want:  []string{chatprompt.ForkStagedFileNote},
		},
		{
			name: "with_text",
			parts: []codersdk.ChatMessagePart{
				codersdk.ChatMessageText("please look"),
				codersdk.ChatMessageForkStagedFile(fileID, name),
			},
			want: []string{"please look", chatprompt.ForkStagedFileNote},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Empty(t, chatprompt.FileIDs(tc.parts))
			raw, err := chatprompt.MarshalParts(tc.parts)
			require.NoError(t, err)
			resolver := func(context.Context, []uuid.UUID) (map[uuid.UUID]chatprompt.FileData, error) {
				t.Error("a staged file must not resolve as a chat file")
				return nil, xerrors.New("unexpected file resolution")
			}
			prompt, err := chatprompt.ConvertMessagesWithFiles(
				context.Background(),
				[]database.ChatMessage{testMsgV1(codersdk.ChatMessageRoleUser, raw)},
				resolver,
				slogtest.Make(t, nil),
				nil,
				uuid.NullUUID{UUID: uuid.New(), Valid: true},
			)
			require.NoError(t, err)
			require.Len(t, prompt, 1)
			require.Equal(t, fantasy.MessageRoleUser, prompt[0].Role)
			require.Len(t, prompt[0].Content, len(tc.want))
			for i, want := range tc.want {
				text, ok := fantasy.AsMessagePart[fantasy.TextPart](prompt[0].Content[i])
				require.True(t, ok, "part %d is not text", i)
				require.Equal(t, want, text.Text)
				require.NotContains(t, text.Text, fileID.String())
				require.NotContains(t, text.Text, name)
			}
		})
	}
}
