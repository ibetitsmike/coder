//go:build linux || darwin

package terraform_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/provisioner/terraform"
	"github.com/coder/coder/v2/provisionersdk/proto"
	"github.com/coder/coder/v2/testutil"
)

func TestModulePool(t *testing.T) {
	t.Parallel()

	org, template, binding := uuid.New(), uuid.NewString(), uuid.NewString()
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "token")
	require.NoError(t, os.WriteFile(tokenPath, []byte("secret-token\n"), 0o600))
	env := []string{
		"CODER_COMPUTE_MODULE_HOST=modules.example.test",
		"CODER_COMPUTE_MODULE_ORGANIZATION_ID=" + org.String(),
		"CODER_COMPUTE_MODULE_TEMPLATE_IDS=" + uuid.NewString() + "," + template,
		"CODER_COMPUTE_MODULE_BINDING_ID=" + binding,
		"CODER_COMPUTE_MODULE_TOKEN_FILE=" + tokenPath,
	}
	_, err := terraform.ModulePoolFromEnv(uuid.New(), env)
	require.ErrorContains(t, err, "organization")
	_, err = terraform.ModulePoolFromEnv(org, append(env, "TF_DATA_DIR="+dir))
	require.ErrorContains(t, err, "TF_DATA_DIR")
	pool, err := terraform.ModulePoolFromEnv(org, env)
	require.NoError(t, err)

	const source = `module "network" {
  source = "modules.example.test/ops/network/aws"
  version = "1.2.0"
}`
	binary := filepath.Join(dir, "terraform")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
case "$1" in
  version) echo '{"terraform_version":"1.9.2"}' ;;
  get)
    test ! -e stale
    test "$TF_TOKEN_modules_example_test" = '%s:%s:secret-token'
    grep -Fx "machine modules.example.test login terraform password $TF_TOKEN_modules_example_test" "$NETRC"
    echo "$NETRC" > netrc-path
    mkdir -p .terraform/modules/network
    echo 'output "id" { value = 1 }' > .terraform/modules/network/main.tf
    echo '{"Modules":[{"Key":"network","Source":"modules.example.test/ops/network/aws","Version":"1.2.0","Dir":".terraform/modules/network"}]}' > .terraform/modules/modules.json ;;
  init)
    test -z "${TF_TOKEN_modules_example_test:-}"
    test ! -e "$(cat netrc-path)"
    case " $* " in *" -get=false "*) ;; *) exit 1 ;; esac ;;
  *) exit 1 ;;
esac
`, org, binding)
	//nolint:gosec // The isolated Terraform stub must be executable.
	require.NoError(t, os.WriteFile(binary, []byte(script), 0o700))
	ctx, api := setupProvisioner(t, &provisionerServeOptions{binaryPath: binary, modulePool: pool})
	config := &proto.Config{TemplateId: &template}
	archive := testutil.CreateTar(t, map[string]string{"main.tf": source})
	resp := sendInitAndGetResp(t, configure(ctx, t, api, config), archive, func(log string) {
		require.NotContains(t, log, "secret-token")
	})
	require.Empty(t, resp.Error)
	require.Empty(t, resp.ModuleFiles)
	require.Len(t, resp.Modules, 1)
	require.Equal(t, "modules.example.test/ops/network/aws", resp.Modules[0].Source)
	stale := testutil.CreateTar(t, map[string]string{"stale": "unapproved"})
	_, build := sendBuildInit(t, configure(ctx, t, api, config), archive, stale)
	require.Empty(t, build.Error)
	require.Len(t, build.Modules, 1)

	for _, tc := range []struct {
		name, id, file, content, denial string
	}{
		{"OtherTemplate", uuid.NewString(), "main.tf", source, "not admitted"},
		{"MissingTemplate", "", "main.tf", source, "not admitted"},
		{"WrongHost", template, "main.tf", strings.ReplaceAll(source, "modules.example.test", "modules.example.test.attacker.test"), "module.read requires"},
		{"Unpinned", template, "main.tf", strings.ReplaceAll(source, "1.2.0", "~> 1.2"), "module.read requires"},
		{"Local", template, "main.tf", `module "m" { source = "./local" }`, "module.read requires"},
		{"Nested", template, "other/main.tf", source, "nested"},
		{"Preloaded", template, ".terraform/modules/modules.json", `{}`, "cached metadata"},
		{"JSON", template, "bypass.tf.json", `{"module":{}}`, "JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := configure(ctx, t, api, &proto.Config{TemplateId: &tc.id})
			got := sendInitAndGetResp(t, sess, testutil.CreateTar(t, map[string]string{tc.file: tc.content}))
			require.Contains(t, got.Error, tc.denial)
		})
	}
}
