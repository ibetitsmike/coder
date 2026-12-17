package chattool_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
)

// TestForkExecuteModelEnvDescription checks what the execute tool tells the
// model. TestForkCommandModelEnv in chatd covers the command environment.
func TestForkExecuteModelEnvDescription(t *testing.T) {
	t.Parallel()

	names := []string{chattool.ForkEnvChatModel, chattool.ForkEnvChatModelProvider, chattool.ForkEnvChatReasoningEffort}

	t.Run("Set", func(t *testing.T) {
		t.Parallel()

		description := chattool.Execute(chattool.ExecuteOptions{
			ForkModelEnv: chattool.ForkCommandModelEnv("claude-sonnet-4-5", "anthropic", ""),
		}).Info().Description
		for _, name := range names {
			assert.Contains(t, description, name)
		}
		assert.NotContains(t, description, "claude-sonnet-4-5", "the description names no values, so a model switch keeps it stable")
	})

	t.Run("Unset", func(t *testing.T) {
		t.Parallel()

		description := chattool.Execute(chattool.ExecuteOptions{}).Info().Description
		for _, name := range names {
			assert.NotContains(t, description, name)
		}
	})
}
