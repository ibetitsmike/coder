package chatd

import (
	"encoding/json"
	"strings"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// forkCLIControlFailedStatuses are the statuses that a completed
// orchestration result reports for work that failed. The tools return them as
// plain results, so without this map bash answers them as a success. A wait
// that times out reports the status of work that still runs, which is not in
// the map.
var forkCLIControlFailedStatuses = map[string]map[string]struct{}{
	forkCLIControlPauseToolID(waitAgentToolName): {"error": {}},
	forkCLIControlPauseToolID(taskToolName):      {"error": {}},
	forkCLIControlPauseToolID(runWorkflowToolName): {
		workflowStatusFailed: {}, workflowStatusInterrupted: {}, workflowStatusStopped: {},
	},
	forkCLIControlPauseToolID(awaitWorkflowToolName): {
		workflowStatusFailed: {}, workflowStatusInterrupted: {}, workflowStatusStopped: {},
	},
}

// forkCLIControlStatus turns a completed orchestration result that reports
// failed work into a tool failure, so the bash call answers with an error
// that holds the tool's full result. Every other result is returned as it is.
// The journal keeps the completed result, so a replay maps it the same way.
func forkCLIControlStatus(result forkclitool.CallResult) forkclitool.CallResult {
	failed, ok := forkCLIControlFailedStatuses[result.ToolID]
	if !ok || result.Status != forkclitool.CallCompleted {
		return result
	}
	var text strings.Builder
	for _, content := range result.Content {
		_, _ = text.WriteString(content.Text)
	}
	var reported struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(text.String()), &reported); err != nil {
		return result
	}
	if _, ok := failed[reported.Status]; !ok {
		return result
	}
	result.Status = forkclitool.CallError
	result.Error = forkclitool.NewError(forkclitool.ErrorToolFailed, text.String())
	result.Content = nil
	return result
}
