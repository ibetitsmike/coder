// Package forkmcpschema is fork code. It turns the full input schema of an
// MCP tool into a copy that one model provider accepts. The MCP server keeps
// validating arguments against its own schema, so a copy may drop
// constraints but never adds them.
package forkmcpschema

import (
	"maps"
	"net/url"
	"regexp"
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
// A schema that names an older draft in $schema is rewritten into 2020-12
// keywords, since the copy carries no $schema.
// Resolve fails on remote, relative, anchor and dynamic references, on
// embedded schema resources, and when the inlined schema would pass the node
// or depth bound. Errors name JSON pointer paths only, never a reference
// value, because a reference URL can hold credentials.
func Resolve(schema map[string]any) (map[string]any, error) {
	// Fragment references resolve against the root. A nested $id starts a
	// resource of its own, which Resolve rejects, so only the root may set it.
	root := maps.Clone(schema)
	delete(root, "$id")
	name, _ := root["$schema"].(string)
	d, err := dialectOf(name)
	if err != nil {
		return nil, err
	}
	if d == draft04 {
		delete(root, "id")
	}
	r := &resolver{root: root, stack: []string{"#"}, dialect: d}
	out, err := r.schema(root, "", 0)
	if err != nil {
		return nil, err
	}
	resolved, ok := out.(map[string]any)
	if !ok {
		return nil, xerrors.New("the schema root resolves to a boolean schema")
	}
	return resolved, nil
}

// dialect is the draft a schema follows. Later constants name older drafts.
type dialect int

const (
	draft2020 dialect = iota
	draft2019
	// draft07 and the drafts below it ignore the keywords next to a $ref.
	draft07
	draft06
	draft04
)

var (
	draftNumber = regexp.MustCompile(`/draft-0(\d)/`)
	draft201909 = regexp.MustCompile(`/draft/2019-09/`)
)

// dialectOf maps a $schema value to its draft. Unknown values follow
// 2020-12, as validators assume.
func dialectOf(schema string) (dialect, error) {
	if draft201909.MatchString(schema) {
		return draft2019, nil
	}
	match := draftNumber.FindStringSubmatch(schema)
	if match == nil {
		return draft2020, nil
	}
	switch match[1] {
	case "7":
		return draft07, nil
	case "6":
		return draft06, nil
	case "4", "5":
		return draft04, nil
	default:
		return 0, xerrors.New("#/$schema: drafts before draft-04 are not supported")
	}
}

// addedIn maps the keywords that 2020-12 validates but older drafts do not
// know to the oldest draft that knows them. An older draft ignores them.
var addedIn = map[string]dialect{
	"prefixItems": draft2020, "$dynamicRef": draft2020, "$dynamicAnchor": draft2020,
	"dependentSchemas": draft2019, "dependentRequired": draft2019, "unevaluatedItems": draft2019,
	"unevaluatedProperties": draft2019, "minContains": draft2019, "maxContains": draft2019,
	"$recursiveRef": draft2019, "$recursiveAnchor": draft2019, "contentSchema": draft2019,
	"if": draft07, "then": draft07, "else": draft07,
	"const": draft06, "contains": draft06, "propertyNames": draft06, "$id": draft06,
}

type resolver struct {
	root  map[string]any
	nodes int
	// stack holds the pointers of the references being inlined.
	stack []string
	// stubs counts the recursion stubs written so far.
	stubs   int
	dialect dialect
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
	s, source, err := r.modernize(s, path)
	if err != nil {
		return nil, err
	}
	for _, keyword := range []string{"$dynamicRef", "$recursiveRef", "$id"} {
		if _, ok := s[keyword]; ok {
			return nil, xerrors.Errorf("%s: %s is not supported", where(path), keyword)
		}
	}
	start := r.stubs
	out := make(map[string]any, len(s))
	widened := map[string]bool{}
	_, hasRef := s["$ref"]
	// Sorted order keeps the error for a schema the same on every run.
	for _, keyword := range slices.Sorted(maps.Keys(s)) {
		if metaKeywords[keyword] || keyword == "$ref" || r.ignored(hasRef, keyword) {
			continue
		}
		stubs := r.stubs
		child, err := r.keyword(keyword, s[keyword], path+"/"+source(keyword), depth)
		if err != nil {
			return nil, err
		}
		out[keyword] = child
		widened[keyword] = r.stubs > stubs
	}
	relax(out, widened)
	var resolved any
	if hasRef {
		var err error
		if resolved, err = r.ref(s["$ref"], path, depth); err != nil {
			return nil, err
		}
	}
	if r.stubs > start {
		// A stub evaluates fewer properties and items than the schema it
		// replaces, which would make unevaluated keywords reject more.
		delete(out, "unevaluatedProperties")
		delete(out, "unevaluatedItems")
	}
	if !hasRef {
		return out, nil
	}
	return withSiblings(resolved, out), nil
}

// ignored reports whether keyword has no effect on a schema node: in the
// legacy drafts, only annotations next to a $ref count. Ignored keywords are
// skipped before they are read, so they cannot fail the resolution.
func (r *resolver) ignored(hasRef bool, keyword string) bool {
	return r.dialect >= draft07 && hasRef && !annotations[keyword]
}

// modernize rewrites the keywords of one schema node of an older draft into
// the 2020-12 keywords that validate the same way, and drops the keywords
// that the draft does not know. It returns a copy and a function that names
// the original keyword of each key, for error paths.
func (r *resolver) modernize(s map[string]any, path string) (map[string]any, func(string) string, error) {
	renamed := map[string]string{}
	source := func(keyword string) string {
		if original, ok := renamed[keyword]; ok {
			return original
		}
		return keyword
	}
	if r.dialect == draft2020 {
		return s, source, nil
	}
	out := maps.Clone(s)
	for keyword, since := range addedIn {
		if r.dialect > since {
			delete(out, keyword)
		}
	}
	// Before 2020-12, an items array is a tuple and additionalItems covers
	// the rest. additionalItems does nothing without an items array.
	additional, hasAdditional := out["additionalItems"]
	delete(out, "additionalItems")
	if tuple, ok := out["items"].([]any); ok {
		delete(out, "items")
		out["prefixItems"] = tuple
		renamed["prefixItems"] = "items"
		if hasAdditional {
			out["items"] = additional
			renamed["items"] = "additionalItems"
		}
	}
	if r.dialect < draft07 {
		return out, source, nil
	}
	// Draft-07 and older split dependencies into the two 2020-12 keywords.
	if dependencies, ok := out["dependencies"].(map[string]any); ok {
		delete(out, "dependencies")
		for name, dependency := range dependencies {
			keyword := "dependentSchemas"
			if _, isList := dependency.([]any); isList {
				keyword = "dependentRequired"
			}
			m, _ := out[keyword].(map[string]any)
			if m == nil {
				m = map[string]any{}
				out[keyword] = m
				renamed[keyword] = "dependencies"
			}
			m[name] = dependency
		}
	}
	// Only draft-04 has boolean exclusive bounds, which modify maximum and
	// minimum. A boolean bound in a later draft is invalid and dropped.
	for bound, limit := range map[string]string{"exclusiveMaximum": "maximum", "exclusiveMinimum": "minimum"} {
		exclusive, isBool := out[bound].(bool)
		if !isBool {
			continue
		}
		delete(out, bound)
		if value, ok := out[limit]; ok && exclusive && r.dialect == draft04 {
			delete(out, limit)
			out[bound] = value
			renamed[bound] = limit
		}
	}
	// A draft-04 id other than a fragment starts an embedded resource. A
	// fragment id names a plain-name anchor, which only matters to
	// references that Resolve already rejects.
	if id, ok := out["id"].(string); ok && r.dialect == draft04 {
		if !strings.HasPrefix(id, "#") {
			return nil, nil, xerrors.Errorf("%s: id is not supported", where(path))
		}
		delete(out, "id")
	}
	return out, source, nil
}

// ref resolves the $ref value of the schema at path.
func (r *resolver) ref(ref any, path string, depth int) (any, error) {
	refPath := path + "/$ref"
	pointer, ok := ref.(string)
	if !ok {
		return nil, xerrors.Errorf("%s: $ref must be a string", where(refPath))
	}
	target, canonical, err := r.lookup(pointer, refPath)
	if err != nil {
		return nil, err
	}
	if slices.Contains(r.stack, canonical) {
		r.stubs++
		return r.cycleStub(target), nil
	}
	r.stack = append(r.stack, canonical)
	resolved, err := r.schema(target, refPath, depth+1)
	r.stack = r.stack[:len(r.stack)-1]
	return resolved, err
}

// relax drops what a recursion stub would tighten. A stub accepts more than
// the schema it replaces. That only widens most keywords, but it makes not
// reject more, changes which if branch applies, lets more oneOf branches
// match at once and lets contains count more items against maxContains.
func relax(out map[string]any, widened map[string]bool) {
	if widened["not"] {
		delete(out, "not")
	}
	if widened["if"] {
		delete(out, "if")
		delete(out, "then")
		delete(out, "else")
	}
	if widened["contains"] {
		delete(out, "maxContains")
	}
	if widened["oneOf"] {
		if _, ok := out["anyOf"]; ok {
			allOf, _ := out["allOf"].([]any)
			out["allOf"] = append(allOf, map[string]any{"anyOf": out["oneOf"]})
		} else {
			out["anyOf"] = out["oneOf"]
		}
		delete(out, "oneOf")
	}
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
		"contains", "propertyNames", "not", "if", "then", "else", "contentSchema":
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

// lookup finds the schema that a local JSON pointer reference names. It
// also returns the percent-decoded reference, so that two spellings of one
// pointer count as the same reference.
func (r *resolver) lookup(ref, path string) (any, string, error) {
	unsupported := xerrors.Errorf("%s: only local JSON pointer references are supported", where(path))
	if !strings.HasPrefix(ref, "#") {
		return nil, "", unsupported
	}
	// The fragment is percent-decoded as a whole before it is split, since
	// %2F decodes to a separator.
	pointer, err := url.PathUnescape(ref[1:])
	if err != nil {
		return nil, "", xerrors.Errorf("%s: the reference is not a valid JSON pointer", where(path))
	}
	if pointer == "" {
		return r.root, "#", nil
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil, "", unsupported
	}
	missing := xerrors.Errorf("%s: the reference names a schema that does not exist", where(path))
	var node any = r.root
	for _, token := range strings.Split(pointer[1:], "/") {
		token = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
		switch n := node.(type) {
		case map[string]any:
			next, ok := n[token]
			if !ok {
				return nil, "", missing
			}
			node = next
		case []any:
			i, err := strconv.Atoi(token)
			if err != nil || i < 0 || i >= len(n) {
				return nil, "", missing
			}
			node = n[i]
		default:
			return nil, "", missing
		}
	}
	return node, "#" + pointer, nil
}

func escapePointer(name string) string {
	return strings.ReplaceAll(strings.ReplaceAll(name, "~", "~0"), "/", "~1")
}

// cycleStub stands in for a recursive reference. It keeps the target's type
// and description so the model still knows the shape, and leaves the rest to
// the MCP server's validation. A type that the target ignores is not kept.
func (r *resolver) cycleStub(target any) any {
	t, ok := target.(map[string]any)
	if !ok {
		return target
	}
	_, hasRef := t["$ref"]
	stub := map[string]any{}
	for _, keyword := range []string{"type", "description"} {
		if value, ok := t[keyword]; ok && !r.ignored(hasRef, keyword) {
			stub[keyword] = deepCopy(value)
		}
	}
	return stub
}

// withSiblings applies the keywords next to a $ref to the resolved target.
// Annotations merge into the target. Validation keywords stay in their own
// schema next to an allOf that holds the target, as the $ref did, because
// keywords such as minContains and contains interact when they share one.
func withSiblings(resolved any, siblings map[string]any) any {
	if len(siblings) == 0 {
		return resolved
	}
	if target, ok := resolved.(map[string]any); ok && onlyAnnotations(siblings) {
		merged := maps.Clone(target)
		maps.Copy(merged, siblings)
		return merged
	}
	if b, _ := resolved.(bool); b {
		return siblings
	}
	allOf, _ := siblings["allOf"].([]any)
	siblings["allOf"] = append([]any{resolved}, allOf...)
	return siblings
}

func onlyAnnotations(schema map[string]any) bool {
	for keyword := range schema {
		if !annotations[keyword] {
			return false
		}
	}
	return true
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
