package coderd

// This file is fork code: it reserves the spawn_agent special model values
// "auto" and "inherit" so no chat model config can be named with them.
//
// spawn_agent interprets model "auto" and "inherit" before it resolves a
// value against the organization's model configs, so a config whose model
// or display name is one of those words could never be selected by name and
// would silently shadow the special behavior. Reserving the words at
// configuration time keeps the two namespaces separate. The same words are
// already reserved as aliases in validateChatModelAliases.

import (
	"fmt"
	"strings"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/codersdk"
)

// validateChatModelConfigNames rejects "auto" and "inherit" as a chat model
// config's primary model or display name, in any letter case, because
// spawn_agent treats those values specially before it resolves a value
// against the configs.
func validateChatModelConfigNames(model string, displayName string) *chatModelConfigProviderModelError {
	reserved := func(name string) bool {
		return strings.EqualFold(name, "auto") || strings.EqualFold(name, "inherit")
	}
	invalid := func(kind string, name string) *chatModelConfigProviderModelError {
		return &chatModelConfigProviderModelError{Response: codersdk.Response{
			Message: "Invalid model config.",
			Detail: fmt.Sprintf(
				"%s %q is reserved: spawn_agent's model %q names the special value instead",
				kind, name, name,
			),
		}}
	}
	if reserved(model) {
		return invalid("model", model)
	}
	if reserved(displayName) {
		return invalid("display name", displayName)
	}
	return nil
}

// validateChatModelConfigNameChange applies validateChatModelConfigNames to
// an update. A config that already carries a reserved name can still be
// updated, for example to disable it; the reservation fires only when the
// request itself changes the model or display name to a reserved value.
// An empty request field keeps the stored value and is never a change.
func validateChatModelConfigNameChange(existing database.ChatModelConfig, model string, displayName string) *chatModelConfigProviderModelError {
	if trimmed := strings.TrimSpace(model); trimmed != "" && !strings.EqualFold(existing.Model, trimmed) {
		if err := validateChatModelConfigNames(trimmed, ""); err != nil {
			return err
		}
	}
	if trimmed := strings.TrimSpace(displayName); trimmed != "" && !strings.EqualFold(existing.DisplayName, trimmed) {
		if err := validateChatModelConfigNames("", trimmed); err != nil {
			return err
		}
	}
	return nil
}
