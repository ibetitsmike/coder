//go:build linux || darwin

package terraform_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/codersdk/drpcsdk"
	"github.com/coder/coder/v2/provisioner/terraform"
	"github.com/coder/coder/v2/provisionersdk"
	"github.com/coder/coder/v2/provisionersdk/proto"
	"github.com/coder/coder/v2/testutil"
)

// setupModulePool serves a pool without changing the upstream setupProvisioner,
// which fork CI would otherwise treat as a fork test that needs Terraform.
func setupModulePool(t *testing.T, binary string, pool *terraform.ModulePool) (context.Context, proto.DRPCProvisionerClient) {
	t.Helper()
	client, server := drpcsdk.MemTransportPipe()
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	options := &terraform.ServeOptions{
		ServeOptions: &provisionersdk.ServeOptions{
			Listener:      server,
			Logger:        testutil.Logger(t),
			WorkDirectory: t.TempDir(),
		},
		ModulePool: pool,
		BinaryPath: binary,
		CachePath:  t.TempDir(),
	}
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
		cancel()
		if err := <-served; err != nil {
			require.ErrorIs(t, err, context.Canceled)
		}
	})
	go func() { served <- terraform.Serve(ctx, options) }()
	return ctx, proto.NewDRPCProvisionerClient(client)
}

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

	const source = `module "network" {
  source = "modules.example.test/ops/network/aws"
  version = "1.2.0"
}`
	archive := testutil.CreateTar(t, map[string]string{"main.tf": source})
	pool, err := terraform.ModulePoolFromEnv(org, append(env, fmt.Sprintf("CODER_COMPUTE_MODULE_IMPORT_SHA256=%x", sha256.Sum256(archive))))
	require.NoError(t, err)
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
	ctx, api := setupModulePool(t, binary, pool)
	version := uuid.NewString()
	first := &proto.Config{TemplateVersionId: &version}
	approved := sendInitAndGetResp(t, configure(ctx, t, api, first), archive)
	require.Empty(t, approved.Error)
	modified := testutil.CreateTar(t, map[string]string{"main.tf": source + "\n"})
	denied := sendInitAndGetResp(t, configure(ctx, t, api, first), modified)
	require.Contains(t, denied.Error, "not admitted")
	config := &proto.Config{TemplateId: &template}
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
		{"OversizedVersion", template, "main.tf", strings.ReplaceAll(source, "1.2.0", "1000000000.0.0"), "module.read requires"},
		{"OversizedName", template, "main.tf", strings.ReplaceAll(source, "/network/", "/"+strings.Repeat("n", 65)+"/"), "module.read requires"},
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
