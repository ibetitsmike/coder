package wsbuilder

// This file is fork code: it routes the sandbox builds of the
// fork-sandbox-provisioner experiment to the runtime host that holds the
// workspace's container. buildTx passes the job tags through
// forkSandboxHostTags in one hook line.

import (
	"maps"
	"net/http"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/provisioner/sandbox"
)

// forkSandboxHostTags adds the sandbox host tag to the job tags of a sandbox
// build whose state records the host of its container, so only a daemon that
// reaches that host acquires the job. It takes the results of
// getProvisionerTags and returns them unchanged for any other build.
func (b *Builder) forkSandboxHostTags(tags map[string]string, err error) (map[string]string, error) {
	if err != nil {
		return nil, err
	}
	template, err := b.getTemplate()
	if err != nil {
		return nil, BuildError{http.StatusInternalServerError, "failed to fetch template", err}
	}
	if template.Provisioner != forkdb.ProvisionerTypeSandbox {
		return tags, nil
	}
	state, err := b.getState()
	if err != nil {
		return nil, BuildError{http.StatusInternalServerError, "compute build state", err}
	}
	return sandboxHostTags(template.Provisioner, state, tags), nil
}

// sandboxHostTags returns tags with the host that state records, for a
// sandbox build whose state records one, and tags itself otherwise.
func sandboxHostTags(provisioner database.ProvisionerType, state []byte, tags map[string]string) map[string]string {
	host := sandbox.StateHost(state)
	if provisioner != forkdb.ProvisionerTypeSandbox || host == "" {
		return tags
	}
	tags = maps.Clone(tags)
	if tags == nil {
		tags = map[string]string{}
	}
	tags[sandbox.HostTag] = host
	return tags
}
