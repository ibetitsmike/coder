package chatstate

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestForkHoldsStagedFiles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		content string
		want    bool
	}{
		{"StagedPart", `[{"type":"text","text":"x"},{"type":"fork-staged-file","file_id":"00000000-0000-0000-0000-000000000001"}]`, true},
		{"TextOnly", `[{"type":"text","text":"x"}]`, false},
		{"TextNamesType", `[{"type":"text","text":"fork-staged-file"}]`, false},
		{"Unparsable", `{"fork-staged-file"`, true},
		{"Empty", ``, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, forkHoldsStagedFiles([]byte(tc.content)))
		})
	}
}
