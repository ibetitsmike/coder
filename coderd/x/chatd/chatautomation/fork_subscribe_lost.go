package chatautomation

import (
	"context"
	"errors"

	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/x/chatd/mcpclient"
)

// This file is fork code: it tells a lost answer to a request from a refusal.

// forkCodeNoAnswer is the code that the MCP SDK puts on an HTTP request that
// failed or that a gateway answered. The server may have run the request.
const forkCodeNoAnswer = -32005

var errForkSubscribeLost = xerrors.New("the MCP server gave no valid answer, so it may hold the subscription. Run list and check this chat's subscriptions before you subscribe again")

// forkRefused reports whether err is a JSON-RPC error answer of the server.
func forkRefused(err error) bool {
	var eventsErr *mcpclient.EventsError
	return errors.As(err, &eventsErr) && eventsErr.Code != forkCodeNoAnswer
}

// forkSubscribeError replaces the error of an events/subscribe that the server
// did not refuse with errForkSubscribeLost.
func forkSubscribeError(ctx context.Context, logger slog.Logger, err error) error {
	if err == nil || forkRefused(err) {
		return err
	}
	logger.Warn(ctx, "mcp server may hold a subscription that it did not confirm", slog.Error(err))
	return errForkSubscribeLost
}
