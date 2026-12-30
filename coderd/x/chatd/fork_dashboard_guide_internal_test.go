package chatd

// This file is fork code: it tests fork-dashboard-guide answer validation.

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/codersdk"
)

func TestDashboardGuideResponse(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("é", dashboardGuideMaxAnswerRunes)
	for _, tc := range []struct {
		name      string
		generated generatedDashboardGuide
		want      codersdk.ForkDashboardGuideAskResponse
		wantErr   bool
	}{
		{"KeepsCatalogGuide", generatedDashboardGuide{Answer: " Add it in AI settings. ", GuideID: " add_mcp_server "}, codersdk.ForkDashboardGuideAskResponse{Answer: "Add it in AI settings.", GuideID: codersdk.ForkDashboardGuideAddMCPServer}, false},
		{"DropsUnknownGuide", generatedDashboardGuide{Answer: "Go to /admin.", GuideID: "/admin"}, codersdk.ForkDashboardGuideAskResponse{Answer: "Go to /admin."}, false},
		{"RejectsEmptyAnswer", generatedDashboardGuide{Answer: "  ", GuideID: "start_chat"}, codersdk.ForkDashboardGuideAskResponse{}, true},
		{"TruncatesLongAnswer", generatedDashboardGuide{Answer: long + "more"}, codersdk.ForkDashboardGuideAskResponse{Answer: long}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := dashboardGuideResponse(tc.generated)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}
