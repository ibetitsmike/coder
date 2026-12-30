package codersdk

// This file is fork code: it holds the organization settings of the
// fork-runaway-guard experiment.

import (
	"context"
	"fmt"
	"net/http"

	"github.com/google/uuid"
)

const (
	// MinForkRunawayThreshold is the lowest count of repeated tool calls. One
	// call repeats nothing.
	MinForkRunawayThreshold = 2
	// MaxForkRunawayThreshold is how many last tool calls the detection sees.
	MaxForkRunawayThreshold = 200
	// MaxForkRunawayCreationLimit is the highest number of chats or workspaces
	// per hour.
	MaxForkRunawayCreationLimit = 10_000
)

// ForkRunawayMode is what the detection of repeated tool calls does.
type ForkRunawayMode string

const (
	// ForkRunawayModeOff stops the detection. The creation limits still apply.
	ForkRunawayModeOff ForkRunawayMode = "off"
	// ForkRunawayModeObserve counts in metrics and the log. Agents and users
	// see nothing.
	ForkRunawayModeObserve ForkRunawayMode = "observe"
	// ForkRunawayModePause also sends the agent a hint, and pauses the chat at
	// the pause of a rule until its user continues it.
	ForkRunawayModePause ForkRunawayMode = "pause"
)

// ForkOrganizationRunawaySettings are the stored settings of an organization.
// A nil field, which is omitted from JSON, uses the default. A set field can be
// higher or lower than the default.
//
// The hint of a rule is always below its pause. When only one of them is set,
// it wins, and the default of the other one moves: the pause up to one above
// the hint, or the hint down to one below the pause.
type ForkOrganizationRunawaySettings struct {
	// Mode is what the detection of repeated tool calls does. The creation
	// limits apply in every mode.
	Mode *ForkRunawayMode `json:"mode,omitempty" enums:"off,observe,pause" example:"observe"`
	// SameResultHint and SameResultPause count the same command with the
	// same result.
	SameResultHint  *int32 `json:"same_result_hint,omitempty" minimum:"2" maximum:"199" example:"15"`
	SameResultPause *int32 `json:"same_result_pause,omitempty" minimum:"3" maximum:"200" example:"30"`
	// SameFailureHint and SameFailurePause count the same command with
	// the same failure.
	SameFailureHint  *int32 `json:"same_failure_hint,omitempty" minimum:"2" maximum:"199" example:"10"`
	SameFailurePause *int32 `json:"same_failure_pause,omitempty" minimum:"3" maximum:"200" example:"20"`
	// SameFailureSlowHint and SameFailureSlowPause count the same failure
	// of a call of 20 seconds or more.
	SameFailureSlowHint  *int32 `json:"same_failure_slow_hint,omitempty" minimum:"2" maximum:"199" example:"30"`
	SameFailureSlowPause *int32 `json:"same_failure_slow_pause,omitempty" minimum:"3" maximum:"200" example:"60"`
	// NoNewCommandHint and NoNewCommandPause count fast calls without a
	// new command.
	NoNewCommandHint  *int32 `json:"no_new_command_hint,omitempty" minimum:"2" maximum:"199" example:"50"`
	NoNewCommandPause *int32 `json:"no_new_command_pause,omitempty" minimum:"3" maximum:"200" example:"100"`
	// MaxChatsPerRootChat is how many chats the agents of one root chat may
	// create in an hour.
	MaxChatsPerRootChat *int32 `json:"max_chats_per_root_chat,omitempty" minimum:"1" maximum:"10000" example:"100"`
	// MaxChatsPerUser is how many chats the agents and automations of one user
	// may create in an hour.
	MaxChatsPerUser *int32 `json:"max_chats_per_user,omitempty" minimum:"1" maximum:"10000" example:"200"`
	// MaxWorkspacesPerRootChat is how many workspaces the agents of one root
	// chat may create in an hour.
	MaxWorkspacesPerRootChat *int32 `json:"max_workspaces_per_root_chat,omitempty" minimum:"1" maximum:"10000" example:"10"`
	// MaxWorkspacesPerUser is how many workspaces the agents and automations
	// of one user may create in an hour.
	MaxWorkspacesPerUser *int32 `json:"max_workspaces_per_user,omitempty" minimum:"1" maximum:"10000" example:"20"`
}

// ForkRunawaySettingValues has a value for every setting that
// ForkOrganizationRunawaySettings describes.
type ForkRunawaySettingValues struct {
	Mode                     ForkRunawayMode `json:"mode" enums:"off,observe,pause" example:"observe"`
	SameResultHint           int32           `json:"same_result_hint" example:"15"`
	SameResultPause          int32           `json:"same_result_pause" example:"30"`
	SameFailureHint          int32           `json:"same_failure_hint" example:"10"`
	SameFailurePause         int32           `json:"same_failure_pause" example:"20"`
	SameFailureSlowHint      int32           `json:"same_failure_slow_hint" example:"30"`
	SameFailureSlowPause     int32           `json:"same_failure_slow_pause" example:"60"`
	NoNewCommandHint         int32           `json:"no_new_command_hint" example:"50"`
	NoNewCommandPause        int32           `json:"no_new_command_pause" example:"100"`
	MaxChatsPerRootChat      int32           `json:"max_chats_per_root_chat" example:"100"`
	MaxChatsPerUser          int32           `json:"max_chats_per_user" example:"200"`
	MaxWorkspacesPerRootChat int32           `json:"max_workspaces_per_root_chat" example:"10"`
	MaxWorkspacesPerUser     int32           `json:"max_workspaces_per_user" example:"20"`
}

// ForkOrganizationRunawaySettingsResponse holds the settings of an
// organization with the defaults and the settings in force.
type ForkOrganizationRunawaySettingsResponse struct {
	// Organization holds the stored settings. A nil field is unset.
	Organization ForkOrganizationRunawaySettings `json:"organization"`
	// Default holds the settings of an organization that stored none.
	Default ForkRunawaySettingValues `json:"default"`
	// Effective holds the settings in force. A set threshold wins over a
	// default threshold.
	Effective ForkRunawaySettingValues `json:"effective"`
}

// ForkOrganizationRunawaySettings returns the runaway settings of an
// organization with the default and effective settings.
func (c *Client) ForkOrganizationRunawaySettings(ctx context.Context, organizationID uuid.UUID) (ForkOrganizationRunawaySettingsResponse, error) {
	path := fmt.Sprintf("/api/v2/chats/fork/organizations/%s/runaway-guard", organizationID)
	return requestJSON[ForkOrganizationRunawaySettingsResponse](ctx, c, http.MethodGet, path, http.StatusOK, nil)
}

// UpdateForkOrganizationRunawaySettings replaces the runaway settings of an
// organization. A field that req leaves out uses the default again.
func (c *Client) UpdateForkOrganizationRunawaySettings(ctx context.Context, organizationID uuid.UUID, req ForkOrganizationRunawaySettings) (ForkOrganizationRunawaySettingsResponse, error) {
	path := fmt.Sprintf("/api/v2/chats/fork/organizations/%s/runaway-guard", organizationID)
	return requestJSON[ForkOrganizationRunawaySettingsResponse](ctx, c, http.MethodPut, path, http.StatusOK, req)
}
