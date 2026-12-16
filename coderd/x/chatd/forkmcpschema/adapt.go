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

// toDraft2020 rewrites, in place, the draft-07 shapes that Resolve keeps in
// a schema that names no draft, since 2020-12 rejects or reads them
// differently. A tuple items array becomes prefixItems, as draft-07 reads
// it. Keywords whose meaning depends on the draft are dropped, so the copy
// accepts at least what either reading accepts. It reports whether it
// dropped anything, and relaxes the keywords that a widened subschema
// would tighten, such as not. A widened node evaluates fewer properties
// and items, so it also drops its unevaluated keywords, as Resolve does
// for recursion stubs.
func toDraft2020(value any) bool {
	s, ok := value.(map[string]any)
	if !ok {
		return false
	}
	widened := false
	drop := func(keyword string) {
		if _, ok := s[keyword]; ok {
			delete(s, keyword)
			widened = true
		}
	}
	if tuple, ok := s["items"].([]any); ok {
		delete(s, "items")
		if _, ok := s["prefixItems"]; ok {
			drop("prefixItems")
		} else {
			s["prefixItems"] = tuple
			if additional, ok := s["additionalItems"]; ok {
				s["items"] = additional
				delete(s, "additionalItems")
			}
		}
	}
	drop("additionalItems")
	drop("dependencies")
	for _, bound := range []string{"exclusiveMinimum", "exclusiveMaximum"} {
		if _, isBool := s[bound].(bool); isBool {
			drop(bound)
		}
	}
	children := map[string]bool{}
	for keyword, value := range s {
		switch keyword {
		case "properties", "patternProperties", "dependentSchemas":
			m, _ := value.(map[string]any)
			for _, child := range m {
				children[keyword] = toDraft2020(child) || children[keyword]
			}
		case "allOf", "anyOf", "oneOf", "prefixItems":
			list, _ := value.([]any)
			for _, child := range list {
				children[keyword] = toDraft2020(child) || children[keyword]
			}
		case "items", "additionalProperties", "unevaluatedItems", "unevaluatedProperties",
			"contains", "propertyNames", "not", "if", "then", "else", "contentSchema":
			children[keyword] = toDraft2020(value)
		}
	}
	relax(s, children)
	for _, w := range children {
		widened = widened || w
	}
	if widened {
		delete(s, "unevaluatedProperties")
		delete(s, "unevaluatedItems")
	}
	return widened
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
		var values []any
		for _, v := range enum {
			if v == nil {
				out["nullable"] = true
			} else {
				values = append(values, v)
			}
		}
		if len(values) > 0 && allStrings(values) {
			out["enum"] = values
		}
		if t := commonType(values); t != "" {
			setDefault(out, "type", t)
		}
	}
	if properties, ok := s["properties"].(map[string]any); ok {
		converted := make(map[string]any, len(properties))
		for name, child := range properties {
			converted[name] = toGemini(child)
		}
		out["properties"] = converted
		// Gemini takes one type per schema, and the fantasy converter
		// reads a schema without a type as a string. Object is the widest
		// type that keeps the properties. Array below is the same case.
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
// so they are not merged. Item schemas merge in mergeUnionItems.
var shapeKeywords = setOf("type", "title", "description")

// flattenComposition merges allOf, anyOf and oneOf branches into s. Keywords
// of s win over keywords of a branch, and properties are unioned. Required
// names union over allOf branches only, since one anyOf branch need not
// hold. The enums of anyOf or oneOf branches union when every branch has
// one. Each branch is flattened once, so the work stays linear in the size
// of the schema.
func flattenComposition(s map[string]any) map[string]any {
	out := make(map[string]any, len(s))
	for keyword, value := range s {
		if keyword != "allOf" && keyword != "anyOf" && keyword != "oneOf" {
			out[keyword] = value
		}
	}
	for _, keyword := range []string{"allOf", "anyOf", "oneOf"} {
		branches, _ := s[keyword].([]any)
		if keyword == "allOf" {
			for _, branch := range branches {
				if b, ok := branch.(map[string]any); ok {
					mergeAllOf(out, flattenComposition(b))
				}
			}
			continue
		}
		if len(branches) == 0 {
			continue
		}
		flat := make([]map[string]any, 0, len(branches))
		for _, branch := range branches {
			b, ok := branch.(map[string]any)
			if !ok {
				// A boolean branch reads as the empty schema, which
				// constrains nothing.
				b = map[string]any{}
			}
			// Flatten first, so a branch that only reads as null
			// after its compositions merge still marks s nullable.
			b = flattenComposition(b)
			if b["type"] == "null" {
				out["nullable"] = true
				continue
			}
			flat = append(flat, b)
		}
		mergeUnion(out, flat)
	}
	return out
}

// mergeAllOf merges src, a flattened allOf branch, into dst. A property that
// both define keeps both schemas.
func mergeAllOf(dst, src map[string]any) {
	for keyword, value := range src {
		switch keyword {
		case "properties":
			merged, _ := dst[keyword].(map[string]any)
			merged = maps.Clone(merged)
			if merged == nil {
				merged = map[string]any{}
			}
			m, _ := value.(map[string]any)
			for name, child := range m {
				if existing, ok := merged[name]; ok {
					merged[name] = map[string]any{"allOf": []any{existing, child}}
					continue
				}
				merged[name] = child
			}
			dst[keyword] = merged
		case "required":
			dst[keyword] = dedupe(append(stringList(dst[keyword]), stringList(value)...))
		default:
			setDefault(dst, keyword, value)
		}
	}
}

// mergeUnion merges the flattened non-null branches of an anyOf or oneOf
// into dst. The copy may accept more than the union but never less, so a
// property keeps a schema only when every branch constrains it, and an enum
// survives only when every branch holds string values only.
func mergeUnion(dst map[string]any, branches []map[string]any) {
	for _, b := range branches {
		for keyword, value := range b {
			if shapeKeywords[keyword] || keyword == "nullable" {
				setDefault(dst, keyword, value)
			}
		}
		if types, ok := b["type"].([]any); ok && slices.Contains(types, any("null")) {
			dst["nullable"] = true
		}
		if value, ok := b["const"]; ok && value == nil {
			dst["nullable"] = true
		}
		if values, ok := b["enum"].([]any); ok && slices.Contains(values, nil) {
			dst["nullable"] = true
		}
	}
	mergeUnionItems(dst, branches)
	var names []string
	defs := map[string][]any{}
	for _, b := range branches {
		properties, _ := b["properties"].(map[string]any)
		for _, name := range slices.Sorted(maps.Keys(properties)) {
			if _, seen := defs[name]; !seen {
				names = append(names, name)
			}
			defs[name] = append(defs[name], properties[name])
		}
	}
	if len(names) > 0 {
		merged, _ := dst["properties"].(map[string]any)
		merged = maps.Clone(merged)
		if merged == nil {
			merged = map[string]any{}
		}
		for _, name := range names {
			children := defs[name]
			switch {
			case merged[name] != nil:
				// The schema of s holds whichever branch matches.
			case len(children) < len(branches):
				// A branch leaves the property unconstrained.
				merged[name] = map[string]any{}
			case len(children) == 1:
				merged[name] = children[0]
			default:
				merged[name] = map[string]any{"anyOf": children}
			}
		}
		dst["properties"] = merged
	}
	if len(branches) == 0 {
		return
	}
	var enum []any
	for _, b := range branches {
		if values, ok := b["enum"].([]any); ok {
			enum = append(enum, values...)
		} else if value, ok := b["const"]; ok {
			enum = append(enum, value)
		} else {
			return
		}
	}
	// Null is held by nullable above, and Gemini enums hold strings only.
	// Other values keep the type they imply, since the fantasy converter
	// reads a missing type as a string.
	enum = slices.DeleteFunc(enum, func(v any) bool { return v == nil })
	if len(enum) > 0 && allStrings(enum) {
		setDefault(dst, "enum", dedupe(enum))
	} else if t := commonType(enum); t != "" {
		setDefault(dst, "type", t)
	}
}

// mergeUnionItems gives dst one items schema that holds the items of every
// branch that accepts an array. A branch without a type accepts arrays too.
// When such a branch leaves its items unconstrained or holds a tuple, or
// when the item schemas differ in type, dst gets no items schema, since a
// Gemini schema holds one type.
func mergeUnionItems(dst map[string]any, branches []map[string]any) {
	if _, ok := dst["items"]; ok {
		return
	}
	if _, ok := dst["prefixItems"]; ok {
		return
	}
	var items []any
	var first map[string]any
	for _, b := range branches {
		if !acceptsArray(b["type"]) {
			continue
		}
		_, isTuple := b["prefixItems"]
		schema, ok := b["items"].(map[string]any)
		if isTuple || !ok {
			return
		}
		if first == nil {
			first = schema
		} else if !sameType(first, schema) {
			return
		}
		items = append(items, schema)
	}
	switch len(items) {
	case 0:
	case 1:
		dst["items"] = items[0]
	default:
		dst["items"] = map[string]any{"anyOf": items}
	}
}

// sameType reports whether two schemas name the same single type.
func sameType(a, b map[string]any) bool {
	t, ok := a["type"].(string)
	return ok && b["type"] == t
}

// acceptsArray reports whether a type keyword admits a JSON array.
func acceptsArray(value any) bool {
	switch t := value.(type) {
	case nil:
		return true
	case string:
		return t == "array"
	case []any:
		return slices.Contains(t, any("array"))
	default:
		return false
	}
}

func setDefault(m map[string]any, key string, value any) {
	if _, ok := m[key]; !ok {
		m[key] = value
	}
}

// commonType names the one JSON type that holds every value, or returns
// "" when the values differ in type. Gemini enums hold strings only, so a
// schema that loses a numeric enum keeps the type it implied.
func commonType(values []any) string {
	common := ""
	for _, v := range values {
		t := jsonType(v)
		switch {
		case common == "" || common == t:
			common = t
		case (common == "integer" && t == "number") || (common == "number" && t == "integer"):
			common = "number"
		default:
			return ""
		}
	}
	return common
}

// jsonType names the JSON type of a decoded value.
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
