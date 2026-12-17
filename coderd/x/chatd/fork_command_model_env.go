package chatd

// This file is fork code: behind the fork-command-model-env experiment it
// names the model of the turn in the environment of each command that the
// execute tool starts. turn_environment.go calls forkCommandModelEnv where it
// builds the execute tool. Upstream does not have it.

import (
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
)

// forkCommandModelEnv returns the model, provider family and reasoning effort
// of the resolved turn as command environment, or nil while the experiment is
// off. It reads only the resolved identity, never the provider name, endpoint
// or credentials of the route. The tools are built per step, so a model switch,
// a fallback or a child override reaches the next command, and a command that
// already runs keeps the environment it started with.
func (p *Server) forkCommandModelEnv(resolved resolvedModelCall) map[string]string {
	if !p.experiments.Enabled(codersdk.ExperimentForkCommandModelEnv) {
		return nil
	}
	return chattool.ForkCommandModelEnv(resolved.resolvedModel, resolved.resolvedProvider, resolved.resolvedEffort)
}
