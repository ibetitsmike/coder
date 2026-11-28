package provisionerdserver

// The fork-sandbox-provisioner experiment runs daemons with a host tag next
// to the untagged built-in daemons. This file holds the acquirer side of it
// and touches acquirer.go in two hook lines.

import (
	"maps"

	"github.com/coder/coder/v2/coderd/database/provisionerjobs"
	"github.com/coder/coder/v2/provisionersdk"
)

// WithForkExactUntaggedWakeups makes a job posting with only the default
// tags wake only a domain with exactly those tags. The database gives such a
// job only to a daemon without other tags, so waking a tagged domain for it
// leaves the untagged daemons asleep until the backup poll.
func WithForkExactUntaggedWakeups(enabled bool) AcquirerOption {
	return func(a *Acquirer) {
		a.forkExactUntagged = enabled
	}
}

// forkWakes reports whether posting p may wake domain d. It follows the
// special case of provisioner_tagset_contains for untagged jobs.
func (d domain) forkWakes(p provisionerjobs.JobPosting) bool {
	if !d.contains(p) {
		return false
	}
	if !d.a.forkExactUntagged || !maps.Equal(p.Tags, map[string]string{
		provisionersdk.TagScope: provisionersdk.ScopeOrganization,
		provisionersdk.TagOwner: "",
	}) {
		return true
	}
	return maps.Equal(map[string]string(d.tags), p.Tags)
}
