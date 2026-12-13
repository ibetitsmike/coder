package terraform

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

// ModulePool grants pool-only access. All admitted templates and their authors
// must be trusted with the mounted credential. Use a dedicated provisioner key,
// isolated filesystem and network egress policy, never a shared provisioner.
type ModulePool struct {
	host      string
	binding   string
	tokenFile string
	templates map[string]bool
	imports   map[[sha256.Size]byte]bool
}

var (
	moduleHost    = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)
	moduleAddress = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*/[a-zA-Z0-9][a-zA-Z0-9_-]*/[a-z0-9]+$`)
	moduleVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	moduleToken   = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
)

// ModulePoolFromEnv enables module policy only for an external daemon whose
// authenticated provisioner key belongs to the configured organization.
func ModulePoolFromEnv(keyOrganization uuid.UUID, env []string) (*ModulePool, error) {
	const prefix = "CODER_COMPUTE_MODULE_"
	enabled := false
	for _, pair := range env {
		if strings.HasPrefix(pair, prefix) && !strings.HasPrefix(pair, prefix+"HOSTS=") {
			enabled = true
			break
		}
	}
	if !enabled {
		//nolint:nilnil // No pool configuration preserves ordinary provisioner behavior.
		return nil, nil
	}
	for _, pair := range env {
		if strings.HasPrefix(pair, "TF_CLI_ARGS") || strings.HasPrefix(pair, "TF_DATA_DIR=") {
			return nil, errors.New("Terraform module pool forbids TF_CLI_ARGS and TF_DATA_DIR overrides")
		}
	}
	if keyOrganization == uuid.Nil || keyOrganization.String() != safeEnvironValue(env, prefix+"ORGANIZATION_ID") {
		return nil, errors.New("Terraform module pool requires a provisioner key for the configured organization")
	}
	binding, err := uuid.Parse(safeEnvironValue(env, prefix+"BINDING_ID"))
	if err != nil || binding == uuid.Nil {
		return nil, errors.New("Terraform module pool requires a binding ID")
	}
	pool := &ModulePool{
		host:      safeEnvironValue(env, prefix+"HOST"),
		tokenFile: safeEnvironValue(env, prefix+"TOKEN_FILE"),
		binding:   keyOrganization.String() + ":" + binding.String(),
		templates: make(map[string]bool),
		imports:   make(map[[sha256.Size]byte]bool),
	}
	if !moduleHost.MatchString(pool.host) || len(pool.host) > 253 || pool.host == "registry.terraform.io" || !filepath.IsAbs(pool.tokenFile) {
		return nil, errors.New("Terraform module pool requires a private registry hostname and absolute token file path")
	}
	for _, raw := range strings.FieldsFunc(safeEnvironValue(env, prefix+"IMPORT_SHA256"), func(r rune) bool { return r == ',' }) {
		digest, err := hex.DecodeString(strings.TrimSpace(raw))
		if err != nil || len(digest) != sha256.Size {
			return nil, errors.New("Terraform module pool requires valid import SHA-256 digests")
		}
		pool.imports[[sha256.Size]byte(digest)] = true
	}
	ids := safeEnvironValue(env, prefix+"TEMPLATE_IDS")
	if ids == "" && len(pool.imports) > 0 {
		return pool, nil
	}
	for raw := range strings.SplitSeq(ids, ",") {
		id, err := uuid.Parse(strings.TrimSpace(raw))
		if err != nil || id == uuid.Nil {
			return nil, errors.New("Terraform module pool requires approved template IDs")
		}
		pool.templates[id.String()] = true
	}
	return pool, nil
}

// First imports have a version but no template ID. Only the exact source tar
// approved by the pool administrator can use that path, never a dry run.
func (p *ModulePool) admitted(id, version string, source []byte) bool {
	if id != "" {
		return p.templates[id]
	}
	v, err := uuid.Parse(version)
	return err == nil && v != uuid.Nil && p.imports[sha256.Sum256(source)]
}

// Keep module installation separate from provider init. A CLI provider mirror
// does not govern modules. The registry rejects nested sources before serving
// an archive, so the only module requests come from the reviewed root files.
func (p *ModulePool) fetch(ctx, killCtx context.Context, e *executor) (err error) {
	modules, err := p.scan(e.files.WorkDirectory())
	if err != nil || len(modules) == 0 {
		return err
	}
	raw, err := os.ReadFile(p.tokenFile)
	token := strings.TrimSpace(string(raw))
	if err != nil || !moduleToken.MatchString(token) {
		return errors.New("cannot read Terraform module pool credential")
	}
	credential := p.binding + ":" + token
	home, err := os.MkdirTemp("", "coder-module-get-")
	if err != nil {
		return fmt.Errorf("create Terraform module home: %w", err)
	}
	defer func() {
		if removeErr := os.RemoveAll(home); removeErr != nil {
			err = errors.Join(err, fmt.Errorf("remove Terraform module credentials: %w", removeErr))
		}
	}()
	netrc := filepath.Join(home, ".netrc")
	if err := os.WriteFile(netrc, fmt.Appendf(nil, "machine %s login terraform password %s\n", p.host, credential), 0o600); err != nil {
		return errors.New("cannot write Terraform module pool credential")
	}
	// Terraform reads TF_TOKEN for discovery, but go-getter uses netrc for
	// archives. Keep both and any downloader output out of provider processes
	// and job logs. Refuse ordinary HTTP(S) egress outside the trusted host.
	name := strings.NewReplacer("-", "__", ".", "_").Replace(p.host)
	env := []string{
		"HOME=" + home,
		"NETRC=" + netrc,
		"TF_TOKEN_" + name + "=" + credential,
		"CHECKPOINT_DISABLE=1",
		"HTTP_PROXY=http://127.0.0.1:0",
		"HTTPS_PROXY=http://127.0.0.1:0",
		"NO_PROXY=" + p.host + ":443",
	}
	for _, k := range []string{"SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if value := os.Getenv(k); value != "" {
			env = append(env, k+"="+value)
		}
	}
	discard := moduleOutput{io.Discard}
	if err := e.execWriteOutput(ctx, killCtx, []string{"get", "-no-color"}, env, discard, discard); err != nil {
		return fmt.Errorf("module.read failed for %s: %w", strings.Join(modules, ", "), err)
	}
	return nil
}

type moduleOutput struct{ io.Writer }

func (moduleOutput) Close() error { return nil }

func (p *ModulePool) scan(root string) ([]string, error) {
	var modules []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := strings.ToLower(d.Name())
		if name == ".terraform" || strings.HasSuffix(name, ".tf.json") ||
			strings.HasSuffix(name, ".tftest.hcl") || strings.HasSuffix(name, ".tftest.json") ||
			strings.HasSuffix(name, "_override.tf") || name == "override.tf" {
			return errors.New("Terraform module pool forbids cached metadata, JSON, tests and overrides")
		}
		if d.IsDir() || !strings.HasSuffix(name, ".tf") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		file, diags := hclsyntax.ParseConfig(data, path, hcl.InitialPos)
		if diags.HasErrors() {
			return errors.New("cannot inspect Terraform module sources in invalid HCL")
		}
		body, ok := file.Body.(*hclsyntax.Body)
		if !ok {
			return errors.New("unsupported Terraform module syntax")
		}
		for _, block := range body.Blocks {
			if block.Type != "module" {
				continue
			}
			if filepath.Dir(path) != root {
				return errors.New("nested Terraform module sources are not supported")
			}
			source := moduleLiteral(block.Body.Attributes["source"])
			version := moduleLiteral(block.Body.Attributes["version"])
			address, ok := strings.CutPrefix(source, p.host+"/")
			if !ok || !moduleAddress.MatchString(address) || !moduleVersion.MatchString(version) {
				return fmt.Errorf("module.read requires source = %q and an exact x.y.z version", p.host+"/namespace/name/provider")
			}
			modules = append(modules, source+"@"+version)
		}
		return nil
	})
	return modules, err
}

func moduleLiteral(attr *hclsyntax.Attribute) string {
	if attr == nil {
		return ""
	}
	expr, ok := attr.Expr.(*hclsyntax.TemplateExpr)
	if !ok || !expr.IsStringLiteral() {
		return ""
	}
	value, _ := expr.Value(nil)
	return value.AsString()
}
