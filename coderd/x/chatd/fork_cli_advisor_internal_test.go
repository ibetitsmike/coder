package chatd

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

func TestForkCLIAdvisorUsed(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		text string
		want bool
	}{
		"Advice":       {text: `{"type":"advice","advice":"split it","remaining_uses":0}`, want: true},
		"LimitReached": {text: `{"type":"limit_reached","remaining_uses":0}`},
		"FailedRun":    {text: `{"type":"error","error":"no model","remaining_uses":1}`},
		"NotAnObject":  {text: "plain text", want: true},
		"Purged":       {want: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result := forkCLIControlStatusResult("advisor", tc.text)
			if tc.text == "" {
				result = forkclitool.CallResult{Status: forkclitool.CallCompleted}
			}
			raw, err := json.Marshal(result)
			require.NoError(t, err)
			require.Equal(t, tc.want, forkCLIAdvisorUsed(raw))
		})
	}
}
