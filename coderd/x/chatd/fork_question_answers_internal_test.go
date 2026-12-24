package chatd

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/codersdk"
)

// forkAnswerText is the text of the answer to the call id with body, as the
// web UI writes it.
func forkAnswerText(id, body string) string {
	text := codersdk.ChatQuestionAnswerPrefix + id + ":"
	if body != "" {
		text += "\n" + body
	}
	return text
}

func forkQuestionAnswer(t *testing.T, part codersdk.ChatMessagePart) codersdk.ChatQuestionAnswerPayload {
	t.Helper()
	answer, ok := codersdk.DecodeChatQuestionAnswer(part)
	require.True(t, ok, "part %+v is a question-answer part", part)
	return answer
}

func TestForkParseQuestionAnswer(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		text string
		want codersdk.ChatQuestionAnswerPayload
		ok   bool
	}{
		{name: "Answer", text: forkAnswerText("call-1", "Postgres\nand Redis"), want: codersdk.ChatQuestionAnswerPayload{ToolCallID: "call-1", Body: "Postgres\nand Redis"}, ok: true},
		{name: "NoBody", text: forkAnswerText("call-1", ""), want: codersdk.ChatQuestionAnswerPayload{ToolCallID: "call-1"}, ok: true},
		{name: "IDWithColon", text: forkAnswerText("call:1", "yes"), want: codersdk.ChatQuestionAnswerPayload{ToolCallID: "call:1", Body: "yes"}, ok: true},
		{name: "SecretLikeBody", text: forkAnswerText("call-1", codersdk.ChatSecretAnswerReport("call-1")), want: codersdk.ChatQuestionAnswerPayload{ToolCallID: "call-1", Body: codersdk.ChatSecretAnswerReport("call-1")}, ok: true},
		{name: "NoPrefix", text: "call-1:\nyes"},
		{name: "PrefixNotFirst", text: "Note. " + forkAnswerText("call-1", "yes")},
		{name: "NoColon", text: codersdk.ChatQuestionAnswerPrefix + "call-1\nyes"},
		{name: "EmptyID", text: codersdk.ChatQuestionAnswerPrefix + ":\nyes"},
		{name: "TextAfterColon", text: codersdk.ChatQuestionAnswerPrefix + "call-1: yes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := forkParseQuestionAnswer(tc.text)
			require.Equal(t, tc.ok, ok)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestForkBuildQuestionAnswers(t *testing.T) {
	t.Parallel()

	on := &Server{experiments: forkVersionedPartsOn()}
	off := &Server{}

	t.Run("UserAnswerBecomesPart", func(t *testing.T) {
		t.Parallel()
		text := forkAnswerText("call-1", "Postgres")
		in := []codersdk.ChatMessagePart{
			codersdk.ChatMessageText(text),
			codersdk.ChatMessageText("Also, hurry."),
		}
		in[0].Audience = codersdk.ChatPartAudienceShared
		got := on.forkStampOrigins(codersdk.ChatPartOriginUser, in, in)
		require.Len(t, got, 2)
		require.Equal(t, text, got[0].Text, "the fallback is the text the user sent")
		require.Equal(t, codersdk.ChatPartOriginUser, got[0].Origin)
		require.Equal(t, codersdk.ChatPartAudienceShared, got[0].Audience, "other fields are kept")
		require.Equal(t, codersdk.ChatQuestionAnswerPayload{ToolCallID: "call-1", Body: "Postgres"}, forkQuestionAnswer(t, got[0]))
		require.Empty(t, got[1].Kind, "other text stays text")
		require.Empty(t, in[0].Kind, "the input is not modified")
	})

	t.Run("UnparsedTextStaysText", func(t *testing.T) {
		t.Parallel()
		for _, text := range []string{
			"call-1:\nPostgres",
			codersdk.ChatQuestionAnswerPrefix + "call-1\r:\nPostgres",
			codersdk.ChatQuestionAnswerPrefix + ":\nPostgres",
		} {
			got := on.forkStampOrigins(codersdk.ChatPartOriginUser, nil, []codersdk.ChatMessagePart{codersdk.ChatMessageText(text)})
			require.Empty(t, got[0].Kind, "text %q", text)
			require.Equal(t, text, got[0].Text)
		}
	})

	t.Run("OtherOriginsStayText", func(t *testing.T) {
		t.Parallel()
		text := forkAnswerText("call-1", "Postgres")
		for _, origin := range []codersdk.ChatPartOrigin{
			codersdk.ChatPartOriginAutomation,
			codersdk.ChatPartOriginDelegation,
			codersdk.ChatPartOriginAgent,
			codersdk.ChatPartOriginExternal,
		} {
			got := on.forkStampOrigins(origin, nil, []codersdk.ChatMessagePart{codersdk.ChatMessageText(text)})
			require.Empty(t, got[0].Kind, "origin %q", origin)
			require.Equal(t, text, got[0].Text)
			require.Equal(t, origin, got[0].Origin)
		}
	})

	t.Run("ExperimentOffStaysText", func(t *testing.T) {
		t.Parallel()
		text := forkAnswerText("call-1", "Postgres")
		got := off.forkStampOrigins(codersdk.ChatPartOriginUser, nil, []codersdk.ChatMessagePart{codersdk.ChatMessageText(text)})
		require.Equal(t, []codersdk.ChatMessagePart{codersdk.ChatMessageText(text)}, got)
	})

	t.Run("IncomingVersionedPartsBecomeText", func(t *testing.T) {
		t.Parallel()
		secret, err := codersdk.NewChatQuestionAnswerPart(codersdk.ChatQuestionAnswerPayload{ToolCallID: "call-1", Secret: true})
		require.NoError(t, err)
		// A caller claims a secret answer with a value in the payload and
		// the text.
		secret.Payload = json.RawMessage(`{"tool_call_id":"call-1","secret":true,"body":"hunter2"}`)
		secret.Text = forkAnswerText("call-1", "hunter2")
		comment, err := codersdk.NewChatInlineCommentPart(codersdk.ChatInlineCommentPayload{SourceMessageID: 1, Occurrence: 1, Quote: "q", Comment: "c"})
		require.NoError(t, err)
		unknown := codersdk.ChatMessagePart{Type: codersdk.ChatMessagePartTypeText, Text: "fallback", Kind: "poll", KindVersion: 3, Payload: json.RawMessage(`{}`)}
		in := []codersdk.ChatMessagePart{secret, comment, unknown}

		for name, stamp := range map[string]func() []codersdk.ChatMessagePart{
			"Off":   func() []codersdk.ChatMessagePart { return off.forkStampOrigins(codersdk.ChatPartOriginUser, in, in) },
			"User":  func() []codersdk.ChatMessagePart { return on.forkStampOrigins(codersdk.ChatPartOriginUser, in, in) },
			"Agent": func() []codersdk.ChatMessagePart { return on.forkStampOrigins(codersdk.ChatPartOriginAgent, in, in) },
		} {
			got := stamp()
			require.Len(t, got, 3, name)
			for i, part := range got {
				answer, isAnswer := codersdk.DecodeChatQuestionAnswer(part)
				require.False(t, isAnswer && answer.Secret, "%s part %d is not secret", name, i)
				require.NotContains(t, part.Text, "hunter2", "%s part %d", name, i)
				require.NotContains(t, string(part.Payload), "hunter2", "%s part %d", name, i)
				if i == 1 && name == "User" {
					// coderd builds the user's inline comments, so they
					// stay; TestForkInlineComments covers them.
					_, ok := codersdk.DecodeChatInlineComment(part)
					require.True(t, ok, "%s part %d", name, i)
					continue
				}
				if i > 0 {
					require.Empty(t, part.Kind, "%s part %d", name, i)
					require.Empty(t, part.Payload, "%s part %d", name, i)
					require.Equal(t, in[i].Text, part.Text, "%s part %d keeps its fallback", name, i)
				}
			}
			if name == "User" {
				// The redacted fallback is again an answer, but never a
				// secret one.
				require.Equal(t, codersdk.ChatQuestionAnswerPayload{ToolCallID: "call-1", Body: codersdk.ChatSecretAnswerReport("call-1")}, forkQuestionAnswer(t, got[0]))
			} else {
				require.Empty(t, got[0].Kind, name)
			}
		}
	})
}

func TestForkMarkSecretAnswerReport(t *testing.T) {
	t.Parallel()

	on := &Server{experiments: forkVersionedPartsOn()}
	off := &Server{}
	report := forkAnswerText("call-1", codersdk.ChatSecretAnswerReport("call-1"))
	decline := forkAnswerText("call-1", codersdk.ChatSecretAnswerDeclineReport())
	send := func(s *Server, ctx context.Context, text string) codersdk.ChatMessagePart {
		in := []codersdk.ChatMessagePart{codersdk.ChatMessageText(text)}
		got := s.forkStampSendOrigins(ctx, SendMessageOptions{}, in, in)
		require.Len(t, got, 1)
		return got[0]
	}

	t.Run("Report", func(t *testing.T) {
		t.Parallel()
		got := send(on, WithSecretAnswerReport(context.Background(), "call-1"), report)
		require.Equal(t, report, got.Text)
		require.Equal(t, codersdk.ChatPartOriginUser, got.Origin)
		require.Equal(t, codersdk.ChatQuestionAnswerPayload{ToolCallID: "call-1", Body: codersdk.ChatSecretAnswerReport("call-1"), Secret: true}, forkQuestionAnswer(t, got))
		var stored codersdk.ChatQuestionAnswerPayload
		require.NoError(t, json.Unmarshal(got.Payload, &stored))
		require.Equal(t, codersdk.ChatSecretAnswerReport("call-1"), stored.Body, "the payload holds only the server's report")
	})

	t.Run("Decline", func(t *testing.T) {
		t.Parallel()
		got := send(on, WithSecretAnswerDecline(context.Background(), "call-1"), decline)
		require.Equal(t, decline, got.Text)
		require.Equal(t, codersdk.ChatQuestionAnswerPayload{ToolCallID: "call-1", Body: codersdk.ChatSecretAnswerDeclineReport(), Declined: true}, forkQuestionAnswer(t, got))
	})

	t.Run("NoReportContext", func(t *testing.T) {
		t.Parallel()
		for _, text := range []string{report, decline} {
			got := send(on, context.Background(), text)
			answer := forkQuestionAnswer(t, got)
			require.False(t, answer.Secret || answer.Declined, "text %q", text)
		}
	})

	t.Run("OtherCallOrText", func(t *testing.T) {
		t.Parallel()
		ctx := WithSecretAnswerReport(context.Background(), "call-2")
		got := forkQuestionAnswer(t, send(on, ctx, report))
		require.False(t, got.Secret, "the report names another call")

		ctx = WithSecretAnswerReport(context.Background(), "call-1")
		got = forkQuestionAnswer(t, send(on, ctx, forkAnswerText("call-1", "hunter2")))
		require.False(t, got.Secret, "the text is not the server's report")
		require.Equal(t, "hunter2", got.Body)

		ctx = WithSecretAnswerDecline(context.Background(), "call-1")
		got = forkQuestionAnswer(t, send(on, ctx, forkAnswerText("call-1", "no")))
		require.False(t, got.Declined, "the text is not the server's decline")
	})

	t.Run("ExperimentOff", func(t *testing.T) {
		t.Parallel()
		got := send(off, WithSecretAnswerReport(context.Background(), "call-1"), report)
		require.Equal(t, codersdk.ChatMessageText(report), got)
	})
}
