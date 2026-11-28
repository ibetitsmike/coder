package provisionerdserver

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/provisionerjobs"
)

// TestForkWakes checks that a posting of an untagged job wakes only the
// untagged domain with the experiment, and every matching domain without it.
func TestForkWakes(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	untagged := Tags{"scope": "organization", "owner": ""}
	tagged := Tags{"scope": "organization", "owner": "", "sandbox-host": "host-1"}
	posting := func(tags map[string]string) provisionerjobs.JobPosting {
		return provisionerjobs.JobPosting{OrganizationID: orgID, ProvisionerType: database.ProvisionerTypeEcho, Tags: tags}
	}
	for _, tc := range []struct {
		name    string
		enabled bool
		domain  Tags
		posting map[string]string
		wakes   bool
	}{
		{name: "UntaggedJobUntaggedDomain", enabled: true, domain: untagged, posting: untagged, wakes: true},
		{name: "UntaggedJobTaggedDomain", enabled: true, domain: tagged, posting: untagged, wakes: false},
		{name: "TaggedJobTaggedDomain", enabled: true, domain: tagged, posting: tagged, wakes: true},
		{name: "TaggedJobUntaggedDomain", enabled: true, domain: untagged, posting: tagged, wakes: false},
		{name: "OffUntaggedJobTaggedDomain", domain: tagged, posting: untagged, wakes: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := &Acquirer{}
			WithForkExactUntaggedWakeups(tc.enabled)(a)
			d := domain{a: a, pt: []database.ProvisionerType{database.ProvisionerTypeEcho}, tags: tc.domain, organizationID: orgID}
			require.Equal(t, tc.wakes, d.forkWakes(posting(tc.posting)))
		})
	}
}
