package wsbuilder

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/provisioner/sandbox"
)

func TestSandboxHostTags(t *testing.T) {
	t.Parallel()

	defaults := map[string]string{"scope": "organization", "owner": ""}
	hosted := []byte(`{"container_id":"sbx-1","host":"host-a"}`)
	for _, tc := range []struct {
		name        string
		provisioner database.ProvisionerType
		state       []byte
		want        map[string]string
	}{
		{
			name: "SandboxWithHost", provisioner: forkdb.ProvisionerTypeSandbox, state: hosted,
			want: map[string]string{"scope": "organization", "owner": "", sandbox.HostTag: "host-a"},
		},
		// Without the sandbox runtime no build is a sandbox build, so no
		// job tag changes.
		{name: "Terraform", provisioner: database.ProvisionerTypeTerraform, state: hosted, want: defaults},
		{name: "FirstBuildOrOrphan", provisioner: forkdb.ProvisionerTypeSandbox, want: defaults},
		{name: "Hostless", provisioner: forkdb.ProvisionerTypeSandbox, state: []byte(`{"container_id":"sbx-1"}`), want: defaults},
		{name: "Corrupt", provisioner: forkdb.ProvisionerTypeSandbox, state: []byte(`{`), want: defaults},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tags := map[string]string{"scope": "organization", "owner": ""}
			require.Equal(t, tc.want, sandboxHostTags(tc.provisioner, tc.state, tags))
			require.Equal(t, defaults, tags, "the input tags must not change")
		})
	}
}
