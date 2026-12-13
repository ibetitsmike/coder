package forkcompute

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

var errModuleNested = errors.New("unsupported nested module source")

// A registry grant covers one exact artifact. Only relative children inside
// the same ZIP are self-contained. Inspect every directory, including those
// not referenced by the root, without extracting or evaluating user code.
func validateModuleArchive(data []byte) error {
	invalid := errors.New("invalid module archive")
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(z.File) > 2048 {
		return invalid
	}
	remaining := int64(32 << 20)
	root := false
	seen := map[string]bool{}
	for _, f := range z.File {
		name := strings.ToLower(strings.TrimSuffix(f.Name, "/"))
		if seen[name] || !fs.ValidPath(name) || strings.ContainsAny(name, ":\\\x00") ||
			strings.Contains("/"+name+"/", "/.terraform/") || strings.HasSuffix(name, ".tf.json") ||
			strings.HasSuffix(name, ".tofu") || strings.HasSuffix(name, ".tofu.json") {
			return invalid
		}
		seen[name] = true
		if f.FileInfo().IsDir() {
			continue
		}
		if !f.Mode().IsRegular() || f.UncompressedSize64 > uint64(remaining) {
			return invalid
		}
		body, err := f.Open()
		if err != nil {
			return invalid
		}
		content, err := io.ReadAll(io.LimitReader(body, remaining+1))
		_ = body.Close()
		remaining -= int64(len(content))
		if err != nil || remaining < 0 {
			return invalid
		}
		if !strings.HasSuffix(name, ".tf") {
			continue
		}
		root = root || !strings.Contains(name, "/")
		if len(content) > 1<<20 || !moduleLocalOnly(content, name) {
			return errModuleNested
		}
	}
	if !root {
		return invalid
	}
	return nil
}

func moduleLocalOnly(content []byte, name string) bool {
	f, diags := hclsyntax.ParseConfig(content, name, hcl.InitialPos)
	if diags.HasErrors() {
		return false
	}
	body, ok := f.Body.(*hclsyntax.Body)
	if !ok {
		return false
	}
	for _, block := range body.Blocks {
		if block.Type != "module" {
			continue
		}
		source := block.Body.Attributes["source"]
		if source == nil {
			return false
		}
		expr, ok := source.Expr.(*hclsyntax.TemplateExpr)
		if !ok || !expr.IsStringLiteral() {
			return false
		}
		value, diags := expr.Value(nil)
		if diags.HasErrors() {
			return false
		}
		local, ok := strings.CutPrefix(value.AsString(), "./")
		if !ok || !fs.ValidPath(local) || strings.ContainsAny(local, ":%?#\\\x00") {
			return false
		}
	}
	return true
}
