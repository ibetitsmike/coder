package coderd

// This file is fork code: it reads the acp_launch of a create chat request
// (#614). chatd checks the workspace and makes the launch.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/httpapi/httperror"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/codersdk"
)

// forkACPLaunch checks the acp_launch of req on its own. It returns req with
// the prompt as its content, so the prompt goes through the checks of a first
// message, and the launch for chatd. A request without acp_launch comes back
// as it is, with a nil launch.
func (api *API) forkACPLaunch(req codersdk.CreateChatRequest) (codersdk.CreateChatRequest, *chatd.ACPLaunch, error) {
	launch := req.ACPLaunch
	if launch == nil {
		return req, nil, nil
	}
	for _, experiment := range []codersdk.Experiment{codersdk.ExperimentForkACPLaunch, codersdk.ExperimentChatACPSubagents} {
		if !api.Experiments.Enabled(experiment) {
			return req, nil, httperror.NewResponseError(http.StatusForbidden, codersdk.Response{
				Message: fmt.Sprintf("acp_launch requires the %s experiment.", experiment),
			})
		}
	}
	detail := ""
	switch {
	case launch.Version != codersdk.ForkACPLaunchVersion:
		detail = fmt.Sprintf("version must be %d.", codersdk.ForkACPLaunchVersion)
	case launch.Wait != codersdk.ForkACPLaunchWaitNone && launch.Wait != codersdk.ForkACPLaunchWaitResult:
		detail = fmt.Sprintf("wait must be %q or %q.", codersdk.ForkACPLaunchWaitNone, codersdk.ForkACPLaunchWaitResult)
	case len(req.Content) > 0:
		detail = "content must be empty, because prompt is the first message. An ACP agent gets text only, no files or images."
	case strings.TrimSpace(launch.Prompt) == "":
		detail = "prompt must not be empty."
	}
	if detail != "" {
		return req, nil, forkACPLaunchInvalid(detail)
	}
	req.Content = []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: launch.Prompt}}
	return req, &chatd.ACPLaunch{
		HarnessID:        launch.Agent,
		WorkingDirectory: launch.WorkingDirectory,
		Config:           launch.Config,
		WaitForResult:    launch.Wait == codersdk.ForkACPLaunchWaitResult,
	}, nil
}

func forkACPLaunchInvalid(detail string) error {
	return httperror.NewResponseError(http.StatusBadRequest, codersdk.Response{Message: "Invalid acp_launch.", Detail: detail})
}

// forkCreateChat creates the chat of opts, after the check of its ACP launch
// against the workspace. ctx must carry the chat owner.
func (api *API) forkCreateChat(ctx context.Context, opts chatd.CreateOptions) (database.Chat, error) {
	opts, err := api.chatDaemon.PrepareACPLaunch(ctx, opts)
	if err != nil {
		return database.Chat{}, err
	}
	return api.chatDaemon.CreateChat(ctx, opts)
}

// forkACPLaunchError returns the response to a refused ACP launch, and nil
// for every other error.
func forkACPLaunchError(err error) error {
	var refused *chatd.ACPLaunchError
	switch {
	case !errors.As(err, &refused):
		return nil
	case refused.NotReady:
		return httperror.NewResponseError(http.StatusConflict, codersdk.Response{Message: "The workspace is not ready for acp_launch.", Detail: refused.Reason})
	default:
		return forkACPLaunchInvalid(refused.Reason)
	}
}
