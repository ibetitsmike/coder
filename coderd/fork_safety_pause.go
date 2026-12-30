package coderd

// This file is fork code: the response to a request that the safety pause of
// the fork-runaway-guard experiment refuses.

import (
	"errors"
	"net/http"

	"github.com/coder/coder/v2/coderd/httpapi/httperror"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/codersdk"
)

func forkSafetyPauseError(err error) error {
	if !errors.Is(err, chatd.ErrChatSafetyPaused) {
		return nil
	}
	return httperror.WrapResponseError(http.StatusConflict, codersdk.Response{
		Message: "The chat is paused because it repeated the same tool calls.",
		Detail:  "The user continues it with a message from the web page or the mobile app.",
	}, err)
}
