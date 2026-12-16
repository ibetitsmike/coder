// Package forkmcpschema is fork code. It turns the full input schema of an
// MCP tool into a copy that one model provider accepts. The MCP server keeps
// validating arguments against its own schema, so a copy may drop
// constraints but never adds them.
package forkmcpschema

import (
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/xerrors"
)

const (
	// maxNodes bounds the schema nodes that inlining references may produce,
	// so a small schema whose references fan out cannot grow without limit.
	maxNodes = 10000
	// maxDepth bounds how deeply schemas may nest after inlining.
	maxDepth = 64
)

// metaKeywords are dropped from every schema node. Inlining makes the
// definition containers unnecessary, and the identifiers would only point
// at schemas the copy no longer holds.
var metaKeywords = setOf("$defs", "definitions", "$schema", "$id", "$anchor", "$comment")

// annotations are $ref siblings that never conflict with the target: a
// sibling value replaces the target's value.
var annotations = setOf("title", "description", "default", "examples", "deprecated", "readOnly", "writeOnly")

func setOf(keys ...string) map[string]bool {
	set := make(map[string]bool, len(keys))
	for _, key := range keys {
		set[key] = true
	}
	return set
}

// Resolve returns a deep copy of schema with every local $ref inlined and
// the definition containers removed. A reference back into a schema that is
// still being inlined becomes a stub with the target's type and description.
// Resolve fails on remote, relative, anchor and dynamic references, and when
// the inlined schema would pass the node or depth bound. Errors name JSON
// pointer paths only, never a reference value, because a reference URL can
// hold credentials.
func Resolve(schema map[string]any) (map[string]any, error) {
	r := &resolver{root: schema, stack: []string{"#"}}
	out, err := r.schema(schema, "", 0)
	if err != nil {
		return nil, err
	}
	resolved, ok := out.(map[string]any)
	if !ok {
		return nil, xerrors.New("the schema root resolves to a boolean schema")
	}
	return resolved, nil
}

type resolver struct {
	root  map[string]any
	nodes int
	// stack holds the pointers of the references being inlined.
	stack []string
}

func where(path string) string { return "#" + path }

func (r *resolver) schema(value any, path string, depth int) (any, error) {
	r.nodes++
	if r.nodes > maxNodes {
		return nil, xerrors.Errorf("%s: the schema expands past %d nodes", where(path), maxNodes)
	}
	if depth > maxDepth {
		return nil, xerrors.Errorf("%s: the schema nests deeper than %d levels", where(path), maxDepth)
	}
	switch s := value.(type) {
	case bool:
		return s, nil
	case map[string]any:
		return r.object(s, path, depth)
	default:
		return nil, xerrors.Errorf("%s: a schema must be an object or a boolean", where(path))
	}
}

func (r *resolver) object(s map[string]any, path string, depth int) (any, error) {
	for _, keyword := range []string{"$dynamicRef", "$recursiveRef"} {
		if _, ok := s[keyword]; ok {
			return nil, xerrors.Errorf("%s: %s is not supported", where(path), keyword)
		}
	}
	out := make(map[string]any, len(s))
	// Sorted order keeps the error for a schema the same on every run.
	for _, keyword := range slices.Sorted(maps.Keys(s)) {
		if metaKeywords[keyword] || keyword == "$ref" {
			continue
		}
		child, err := r.keyword(keyword, s[keyword], path+"/"+keyword, depth)
		if err != nil {
			return nil, err
		}
		out[keyword] = child
	}
	ref, ok := s["$ref"]
	if !ok {
		return out, nil
	}
	refPath := path + "/$ref"
	pointer, ok := ref.(string)
	if !ok {
		return nil, xerrors.Errorf("%s: $ref must be a string", where(refPath))
	}
	target, err := r.lookup(pointer, refPath)
	if err != nil {
		return nil, err
	}
	if slices.Contains(r.stack, pointer) {
		return withSiblings(cycleStub(target), out), nil
	}
	r.stack = append(r.stack, pointer)
	resolved, err := r.schema(target, refPath, depth+1)
	r.stack = r.stack[:len(r.stack)-1]
	if err != nil {
		return nil, err
	}
	return withSiblings(resolved, out), nil
}

// keyword copies one keyword value, resolving the subschemas it holds.
// Values of other keywords, such as enum, const and default, are data and
// are copied as they are.
func (r *resolver) keyword(keyword string, value any, path string, depth int) (any, error) {
	switch keyword {
	case "properties", "patternProperties", "dependentSchemas", "dependencies":
		return r.schemaMap(keyword, value, path, depth)
	case "items":
		if _, ok := value.([]any); ok {
			return r.schemaList(value, path, depth)
		}
		return r.schema(value, path, depth+1)
	case "additionalItems", "additionalProperties", "unevaluatedItems", "unevaluatedProperties",
		"contains", "propertyNames", "not", "if", "then", "else":
		return r.schema(value, path, depth+1)
	case "allOf", "anyOf", "oneOf", "prefixItems":
		return r.schemaList(value, path, depth)
	default:
		return deepCopy(value), nil
	}
}

// schemaMap resolves the subschemas of a keyword that maps names to
// schemas. Draft-07 dependencies also maps names to lists of properties.
func (r *resolver) schemaMap(keyword string, value any, path string, depth int) (any, error) {
	m, ok := value.(map[string]any)
	if !ok {
		return nil, xerrors.Errorf("%s: must be an object", where(path))
	}
	out := make(map[string]any, len(m))
	for _, name := range slices.Sorted(maps.Keys(m)) {
		if list, isList := m[name].([]any); isList && keyword == "dependencies" {
			out[name] = deepCopy(list)
			continue
		}
		resolved, err := r.schema(m[name], path+"/"+escapePointer(name), depth+1)
		if err != nil {
			return nil, err
		}
		out[name] = resolved
	}
	return out, nil
}

func (r *resolver) schemaList(value any, path string, depth int) (any, error) {
	list, ok := value.([]any)
	if !ok {
		return nil, xerrors.Errorf("%s: must be an array", where(path))
	}
	out := make([]any, len(list))
	for i, child := range list {
		resolved, err := r.schema(child, path+"/"+strconv.Itoa(i), depth+1)
		if err != nil {
			return nil, err
		}
		out[i] = resolved
	}
	return out, nil
}

// lookup finds the schema that a local JSON pointer reference names.
func (r *resolver) lookup(ref, path string) (any, error) {
	if ref == "#" {
		return r.root, nil
	}
	if !strings.HasPrefix(ref, "#/") {
		return nil, xerrors.Errorf("%s: only local JSON pointer references are supported", where(path))
	}
	missing := xerrors.Errorf("%s: the reference names a schema that does not exist", where(path))
	var node any = r.root
	for _, token := range strings.Split(ref[2:], "/") {
		unescaped, err := url.PathUnescape(token)
		if err != nil {
			return nil, xerrors.Errorf("%s: the reference is not a valid JSON pointer", where(path))
		}
		unescaped = strings.ReplaceAll(strings.ReplaceAll(unescaped, "~1", "/"), "~0", "~")
		switch n := node.(type) {
		case map[string]any:
			next, ok := n[unescaped]
			if !ok {
				return nil, missing
			}
			node = next
		case []any:
			i, err := strconv.Atoi(unescaped)
			if err != nil || i < 0 || i >= len(n) {
				return nil, missing
			}
			node = n[i]
		default:
			return nil, missing
		}
	}
	return node, nil
}

func escapePointer(name string) string {
	return strings.ReplaceAll(strings.ReplaceAll(name, "~", "~0"), "/", "~1")
}

// cycleStub stands in for a recursive reference. It keeps the target's type
// and description so the model still knows the shape, and leaves the rest to
// the MCP server's validation.
func cycleStub(target any) any {
	t, ok := target.(map[string]any)
	if !ok {
		return target
	}
	stub := map[string]any{}
	for _, keyword := range []string{"type", "description"} {
		if value, ok := t[keyword]; ok {
			stub[keyword] = deepCopy(value)
		}
	}
	return stub
}

// withSiblings applies the keywords next to a $ref to the resolved target.
// Annotations and new keywords merge into the target; a validation keyword
// that the target also sets keeps both schemas under allOf.
func withSiblings(resolved any, siblings map[string]any) any {
	if len(siblings) == 0 {
		return resolved
	}
	target, ok := resolved.(map[string]any)
	if !ok {
		if b, _ := resolved.(bool); b {
			return siblings
		}
		return map[string]any{"allOf": []any{resolved, siblings}}
	}
	for keyword := range siblings {
		if _, conflict := target[keyword]; conflict && !annotations[keyword] {
			return map[string]any{"allOf": []any{target, siblings}}
		}
	}
	merged := make(map[string]any, len(target)+len(siblings))
	maps.Copy(merged, target)
	maps.Copy(merged, siblings)
	return merged
}

func deepCopy(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, child := range v {
			out[key] = deepCopy(child)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, child := range v {
			out[i] = deepCopy(child)
		}
		return out
	case []string:
		return slices.Clone(v)
	default:
		return v
	}
}
