package forkdb_test

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database/forkdb"
)

func TestValidateChatNestedCallEffectiveInput(t *testing.T) {
	t.Parallel()

	limit := forkdb.MaxChatNestedCallEffectiveInputBytes
	largest := `{"a":"` + strings.Repeat("x", limit-8) + `"}`
	require.Len(t, largest, limit)
	for name, tc := range map[string]struct {
		input sql.NullString
		bytes int32
		ok    bool
	}{
		"object":             {sql.NullString{String: `{"a": 1}`, Valid: true}, 8, true},
		"largest":            {sql.NullString{String: largest, Valid: true}, int32(limit), true},
		"oversized absent":   {sql.NullString{}, int32(limit) + 1, true},
		"array":              {sql.NullString{String: `[1]`, Valid: true}, 3, false},
		"broken":             {sql.NullString{String: `{"a":`, Valid: true}, 5, false},
		"wrong length":       {sql.NullString{String: `{}`, Valid: true}, 3, false},
		"absent in range":    {sql.NullString{}, int32(limit), false},
		"too large by bytes": {sql.NullString{String: `{"a":"` + strings.Repeat("x", limit-7) + `"}`, Valid: true}, int32(limit) + 1, false},
	} {
		err := forkdb.ValidateChatNestedCallEffectiveInput(tc.input, tc.bytes)
		if tc.ok {
			require.NoError(t, err, name)
		} else {
			require.ErrorIs(t, err, forkdb.ErrInvalidChatNestedCallEffectiveInput, name)
		}
	}
}
