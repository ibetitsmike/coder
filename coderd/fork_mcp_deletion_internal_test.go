package coderd

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// TestForkChatsOfMCPServerGate checks that a delete runs no fork query with
// the experiment off or without a chat daemon. Any query on the nil store
// fails.
func TestForkChatsOfMCPServerGate(t *testing.T) {
	t.Parallel()

	on := codersdk.Experiments{codersdk.ExperimentForkMCPAvailability}
	for name, api := range map[string]*API{
		"ExperimentOff": {chatDaemon: &chatd.Server{}},
		"NoChatDaemon":  {Experiments: on},
	} {
		chatIDs, err := api.forkChatsOfMCPServer(testutil.Context(t, testutil.WaitShort), nil, uuid.New())
		require.NoError(t, err, name)
		require.Empty(t, chatIDs, name)
	}
	_, err := (&API{Experiments: on, chatDaemon: &chatd.Server{}}).forkChatsOfMCPServer(testutil.Context(t, testutil.WaitShort), nil, uuid.New())
	require.Error(t, err, "the nil store does not answer queries")
}
