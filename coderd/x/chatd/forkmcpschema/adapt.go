package forkmcpschema

import (
	"maps"
	"math"
	"slices"
	"strings"

	fantasyanthropic "charm.land/fantasy/providers/anthropic"
	fantasybedrock "charm.land/fantasy/providers/bedrock"
	fantasygoogle "charm.land/fantasy/providers/google"
	"golang.org/x/xerrors"
)

// Family names the schema dialect that a group of providers accepts.
type Family string

const (
	// FamilyOpenAI accepts the schema as Resolve returns it. OpenAI and
	// the OpenAI-compatible providers use it.
	FamilyOpenAI Family = "openai"
	// FamilyAnthropic accepts JSON Schema draft 2020-12 only. Anthropic and
	// Bedrock use it.
	FamilyAnthropic Family = "anthropic"
	// FamilyGoogle accepts the OpenAPI schema subset of Gemini.
	FamilyGoogle Family = "google"
)

// FamilyFor returns the most restrictive family among the providers that a
// request passes through, such as the client's provider and the provider
// the request is routed to.
func FamilyFor(providers ...string) Family {
	family := FamilyOpenAI
	for _, provider := range providers {
		switch strings.ToLower(strings.TrimSpace(provider)) {
		case fantasygoogle.Name:
			return FamilyGoogle
		case fantasyanthropic.Name, fantasybedrock.Name:
			family = FamilyAnthropic
		}
	}
	return family
}

// Adapt converts the full input schema of an MCP tool into the properties
// and required list that the provider family accepts. Providers receive
// only those two root keywords, so the properties and required names of
// root allOf branches move to the root. Adapt returns an error when no safe
// conversion exists, and the caller then leaves the tool out.
func Adapt(schema map[string]any, family Family) (properties map[string]any, required []string, err error) {
	resolved, err := Resolve(schema)
	if err != nil {
		return nil, nil, err
	}
	if !acceptsObject(resolved["type"]) {
		return nil, nil, xerrors.New("#/type: the schema root must accept an object")
	}
	switch family {
	case FamilyAnthropic:
		toDraft2020(resolved)
	case FamilyGoogle:
		resolved = toGemini(resolved)
	}
	properties = map[string]any{}
	if err := collectRoot(resolved, "#", properties, &required); err != nil {
		return nil, nil, err
	}
	return properties, dedupe(required), nil
}

func acceptsObject(t any) bool {
	switch t := t.(type) {
	case nil:
		return true
	case string:
		return t == "object"
	case []any:
		return slices.Contains(t, any("object"))
	default:
		return false
	}
}

// collectRoot adds the properties and required names of s and of its allOf
// branches. Every allOf branch applies to the arguments, so its properties
// and required names hold at the root too. A property that two of them
// define keeps both schemas.
func collectRoot(s map[string]any, path string, properties map[string]any, required *[]string) error {
	if value, ok := s["properties"]; ok {
		m, ok := value.(map[string]any)
		if !ok {
			return xerrors.Errorf("%s/properties: must be an object", path)
		}
		for _, name := range slices.Sorted(maps.Keys(m)) {
			if existing, ok := properties[name]; ok {
				properties[name] = map[string]any{"allOf": []any{existing, m[name]}}
				continue
			}
			properties[name] = m[name]
		}
	}
	if value, ok := s["required"]; ok {
		names, ok := asStrings(value)
		if !ok {
			return xerrors.Errorf("%s/required: must be an array of strings", path)
		}
		*required = append(*required, names...)
	}
	branches, _ := s["allOf"].([]any)
	for _, branch := range branches {
		if b, ok := branch.(map[string]any); ok {
			if err := collectRoot(b, path+"/allOf", properties, required); err != nil {
				return err
			}
		}
	}
	return nil
}

// eachSubschema applies fn to each subschema that s holds.
func eachSubschema(s map[string]any, fn func(any)) {
	for keyword, value := range s {
		switch keyword {
		case "properties", "patternProperties", "dependentSchemas":
			m, _ := value.(map[string]any)
			for _, child := range m {
				fn(child)
			}
		case "allOf", "anyOf", "oneOf", "prefixItems":
			list, _ := value.([]any)
			for _, child := range list {
				fn(child)
			}
		case "items", "additionalProperties", "unevaluatedItems", "unevaluatedProperties",
			"contains", "propertyNames", "not", "if", "then", "else", "contentSchema":
			fn(value)
		}
	}
}

// toDraft2020 rewrites, in place, the draft-07 shapes that Resolve keeps in
// a schema that names no draft, since 2020-12 rejects or reads them
// differently. A tuple items array becomes prefixItems, as draft-07 reads
// it. Keywords whose meaning depends on the draft are dropped, so the copy
// accepts at least what either reading accepts.
func toDraft2020(value any) {
	s, ok := value.(map[string]any)
	if !ok {
		return
	}
	if tuple, ok := s["items"].([]any); ok {
		delete(s, "items")
		if _, ok := s["prefixItems"]; ok {
			delete(s, "prefixItems")
		} else {
			s["prefixItems"] = tuple
			if additional, ok := s["additionalItems"]; ok {
				s["items"] = additional
			}
		}
	}
	delete(s, "additionalItems")
	delete(s, "dependencies")
	for _, bound := range []string{"exclusiveMinimum", "exclusiveMaximum"} {
		if _, isBool := s[bound].(bool); isBool {
			delete(s, bound)
		}
	}
	eachSubschema(s, toDraft2020)
}

// geminiKeywords are the keywords of the Gemini schema subset that copy
// over unchanged.
var geminiKeywords = []string{
	"format", "title", "description", "pattern",
	"minimum", "maximum", "minLength", "maxLength",
	"minItems", "maxItems", "minProperties", "maxProperties",
}

// toGemini reduces a schema to the Gemini subset: one type per schema, no
// composition keywords, string enums only and a single items schema. A
// tuple becomes an array of any items.
func toGemini(value any) map[string]any {
	s, ok := value.(map[string]any)
	if !ok {
		return map[string]any{}
	}
	s = flattenComposition(s)
	out := map[string]any{}
	types, _ := s["type"].([]any)
	if t, ok := s["type"].(string); ok {
		types = []any{t}
	}
	for _, t := range types {
		if t == "null" {
			out["nullable"] = true
		} else if name, ok := t.(string); ok && out["type"] == nil {
			out["type"] = name
		}
	}
	if nullable, _ := s["nullable"].(bool); nullable {
		out["nullable"] = true
	}
	for _, keyword := range geminiKeywords {
		if v, ok := s[keyword]; ok {
			out[keyword] = v
		}
	}
	enum, _ := s["enum"].([]any)
	if c, ok := s["const"]; ok && enum == nil {
		enum = []any{c}
	}
	if len(enum) > 0 {
		if allStrings(enum) {
			out["enum"] = enum
		}
		setDefault(out, "type", jsonType(enum[0]))
	}
	if properties, ok := s["properties"].(map[string]any); ok {
		converted := make(map[string]any, len(properties))
		for name, child := range properties {
			converted[name] = toGemini(child)
		}
		out["properties"] = converted
		setDefault(out, "type", "object")
		var required []any
		for _, name := range stringList(s["required"]) {
			if _, ok := properties[name]; ok {
				required = append(required, name)
			}
		}
		if len(required) > 0 {
			out["required"] = required
		}
	}
	items := s["items"]
	_, isTuple := s["prefixItems"]
	if _, ok := items.([]any); ok || isTuple {
		items = map[string]any{}
	}
	if items != nil {
		out["items"] = toGemini(items)
		setDefault(out, "type", "array")
	}
	if out["type"] == "array" && out["items"] == nil {
		out["items"] = map[string]any{}
	}
	// A union of an object and another type keeps the type of its first
	// branch, so drop the shape of the other branch.
	if out["type"] != "object" {
		delete(out, "properties")
		delete(out, "required")
	}
	if out["type"] != "array" {
		delete(out, "items")
	}
	return out
}

// shapeKeywords are the keywords that an anyOf or oneOf branch lends to the
// Gemini copy. Gemini has no union, so the first branch picks the type.
// Constraints of one branch would reject the arguments of another branch,
// so they are not merged.
var shapeKeywords = setOf("type", "properties", "items", "prefixItems", "title", "description")

// flattenComposition merges allOf, anyOf and oneOf branches into s. Keywords
// of s win over keywords of a branch, and properties are unioned. Required
// names union over allOf branches only, since one anyOf branch need not
// hold. The enums of anyOf or oneOf branches union when every branch has
// one.
func flattenComposition(s map[string]any) map[string]any {
	out := make(map[string]any, len(s))
	for keyword, value := range s {
		if keyword != "allOf" && keyword != "anyOf" && keyword != "oneOf" {
			out[keyword] = value
		}
	}
	for _, keyword := range []string{"allOf", "anyOf", "oneOf"} {
		branches, _ := s[keyword].([]any)
		for _, branch := range branches {
			b, ok := branch.(map[string]any)
			if !ok {
				continue
			}
			if keyword != "allOf" && b["type"] == "null" {
				out["nullable"] = true
				continue
			}
			mergeBranch(out, flattenComposition(b), keyword)
		}
		if keyword != "allOf" {
			if enum, ok := unionEnum(branches); ok {
				setDefault(out, "enum", enum)
			}
		}
	}
	return out
}

// unionEnum returns the strings that the non-null branches allow, or false
// when a branch allows more than string enums or consts. Gemini enums hold
// strings only.
func unionEnum(branches []any) ([]any, bool) {
	var enum []any
	for _, branch := range branches {
		b, ok := branch.(map[string]any)
		if !ok {
			return nil, false
		}
		if b["type"] == "null" {
			continue
		}
		b = flattenComposition(b)
		if values, ok := b["enum"].([]any); ok {
			enum = append(enum, values...)
		} else if value, ok := b["const"]; ok {
			enum = append(enum, value)
		} else {
			return nil, false
		}
	}
	if !allStrings(enum) {
		return nil, false
	}
	return dedupe(enum), len(enum) > 0
}

// mergeBranch merges src, a branch of the composition keyword, into dst.
func mergeBranch(dst, src map[string]any, composition string) {
	all := composition == "allOf"
	for keyword, value := range src {
		switch {
		case keyword == "properties":
			// A property that both define keeps both schemas, combined
			// the way the branch combines with s.
			combine := "anyOf"
			if all {
				combine = "allOf"
			}
			merged, _ := dst[keyword].(map[string]any)
			merged = maps.Clone(merged)
			if merged == nil {
				merged = map[string]any{}
			}
			m, _ := value.(map[string]any)
			for name, child := range m {
				if existing, ok := merged[name]; ok {
					merged[name] = map[string]any{combine: []any{existing, child}}
					continue
				}
				merged[name] = child
			}
			dst[keyword] = merged
		case keyword == "required":
			if all {
				dst[keyword] = dedupe(append(stringList(dst[keyword]), stringList(value)...))
			}
		case all || shapeKeywords[keyword] || keyword == "nullable":
			setDefault(dst, keyword, value)
		}
	}
}

func setDefault(m map[string]any, key string, value any) {
	if _, ok := m[key]; !ok {
		m[key] = value
	}
}

// jsonType names the JSON type of a decoded value. Gemini enums hold strings
// only, so a schema that loses a numeric enum keeps the type it implied.
func jsonType(value any) string {
	switch v := value.(type) {
	case bool:
		return "boolean"
	case float64:
		if v == math.Trunc(v) {
			return "integer"
		}
		return "number"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	default:
		return "string"
	}
}

func allStrings(values []any) bool {
	for _, v := range values {
		if _, ok := v.(string); !ok {
			return false
		}
	}
	return true
}

func dedupe[T comparable](values []T) []T {
	var out []T
	for _, v := range values {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

func stringList(value any) []string {
	list, _ := asStrings(value)
	return list
}

// asStrings reads a JSON array of strings, which decodes as []any and which
// Go callers build as []string.
func asStrings(value any) ([]string, bool) {
	switch list := value.(type) {
	case []string:
		return slices.Clone(list), true
	case []any:
		out := make([]string, 0, len(list))
		for _, v := range list {
			s, ok := v.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	default:
		return nil, false
	}
}
