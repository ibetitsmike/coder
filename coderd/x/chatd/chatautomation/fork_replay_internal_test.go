package chatautomation

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/x/chatd/mcpclient"
)

func TestForkRefused(t *testing.T) {
	t.Parallel()

	answer := func(code int64) error { return &mcpclient.EventsError{Code: code, Message: "m"} }
	for _, tc := range []struct {
		name    string
		err     error
		refused bool
	}{
		{name: "ServerRefused", err: answer(-32024), refused: true},
		{name: "CallbackEndpointError", err: answer(codeCallbackEndpointError), refused: true},
		{name: "WrappedRefusal", err: xerrors.Errorf("subscribe: %w", answer(-32602)), refused: true},
		{name: "LostAnswer", err: answer(forkCodeRejected)},
		{name: "ClientClosing", err: answer(forkCodeClientClosing)},
		{name: "ServerClosing", err: answer(forkCodeServerClosing)},
		{name: "UnknownSDKError", err: answer(forkCodeUnknown)},
		{name: "InternalError", err: answer(-32603)},
		{name: "PlainError", err: xerrors.New("update grant: connection refused")},
		{name: "Canceled", err: context.Canceled},
		{name: "Nil"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.refused, forkRefused(tc.err))
		})
	}
}
