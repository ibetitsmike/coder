package forktoolcli

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/xerrors"
)

// FlagType is the value a flag takes.
type FlagType string

const (
	FlagString  FlagType = "string"
	FlagInteger FlagType = "integer"
	FlagNumber  FlagType = "number"
	FlagBoolean FlagType = "boolean"
	// FlagJSON takes a JSON value. Objects, arrays of objects, unions and
	// properties without a type use it, so the CLI never guesses a type.
	FlagJSON FlagType = "json"
)

// Reserved flags belong to the CLI. A property with one of these names is
// set only through --json.
var reservedFlags = []string{"help", "output", "no-attach", "json"}

// maxRefDepth bounds $ref chains and nested unions.
const maxRefDepth = 8

// Flag is one top-level property of a tool's input schema.
type Flag struct {
	Name        string   `json:"name"`
	Type        FlagType `json:"type"`
	Repeated    bool     `json:"repeated,omitempty"`
	Required    bool     `json:"required,omitempty"`
	Description string   `json:"description,omitempty"`
	Enum        []string `json:"enum,omitempty"`
	// JSONOnly says why the property has no flag and is set only
	// through --json.
	JSONOnly string `json:"json_only,omitempty"`
}

// SchemaFlags returns the flags of an input schema, sorted by name.
func SchemaFlags(schema json.RawMessage) ([]Flag, error) {
	var root map[string]any
	if len(bytes.TrimSpace(schema)) == 0 {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(schema))
	decoder.UseNumber()
	if err := decoder.Decode(&root); err != nil {
		return nil, xerrors.Errorf("the tool's input schema is not a JSON object: %w", err)
	}
	node, ok := resolve(root, root, 0)
	if !ok {
		return nil, xerrors.New("the tool's input schema has an unresolvable $ref")
	}
	if typ, ok := node["type"].(string); ok && typ != "object" {
		return nil, xerrors.Errorf("the tool's input schema has type %q, not object", typ)
	}
	properties, _ := node["properties"].(map[string]any)
	required, _ := node["required"].([]any)

	flags := make([]Flag, 0, len(properties))
	for name, raw := range properties {
		property, _ := raw.(map[string]any)
		flag := Flag{Name: name, Type: FlagJSON, Required: slices.Contains(required, any(name))}
		if property != nil {
			if resolved, ok := resolve(root, property, 0); ok {
				property = resolved
			}
			flag.Type, flag.Repeated = flagType(root, property, 0)
			flag.Description, _ = property["description"].(string)
			flag.Enum = enumValues(property)
		}
		switch {
		case slices.Contains(reservedFlags, name):
			flag.JSONOnly = "--" + name + " is a coder tool flag"
		case !flagName(name):
			flag.JSONOnly = "the name cannot be a flag"
		}
		flags = append(flags, flag)
	}
	slices.SortFunc(flags, func(a, b Flag) int { return strings.Compare(a.Name, b.Name) })
	// --no-X negates the boolean X, so a field named no-X would be
	// ambiguous on the command line.
	for i, flag := range flags {
		base, ok := strings.CutPrefix(flag.Name, "no-")
		if !ok || flag.JSONOnly != "" {
			continue
		}
		j, found := slices.BinarySearchFunc(flags, base, func(f Flag, name string) int { return strings.Compare(f.Name, name) })
		if found && flags[j].JSONOnly == "" && flags[j].Type == FlagBoolean && !flags[j].Repeated {
			flags[i].JSONOnly = "--" + flag.Name + " negates --" + base
		}
	}
	return flags, nil
}

// flagName reports whether a property name can be spelled as --name.
func flagName(name string) bool {
	if name == "" || strings.HasPrefix(name, "-") || strings.Contains(name, "=") {
		return false
	}
	return !strings.ContainsFunc(name, func(r rune) bool {
		return unicode.IsSpace(r) || !unicode.IsPrint(r)
	})
}

// resolve follows local $ref pointers such as #/$defs/Name.
func resolve(root, node map[string]any, depth int) (map[string]any, bool) {
	for ; depth <= maxRefDepth; depth++ {
		ref, ok := node["$ref"].(string)
		if !ok {
			return node, true
		}
		pointer, ok := strings.CutPrefix(ref, "#")
		if !ok {
			return nil, false
		}
		var target any = root
		for _, segment := range strings.Split(strings.TrimPrefix(pointer, "/"), "/") {
			if segment == "" && pointer == "" {
				break
			}
			segment = strings.ReplaceAll(strings.ReplaceAll(segment, "~1", "/"), "~0", "~")
			object, ok := target.(map[string]any)
			if !ok {
				return nil, false
			}
			target = object[segment]
		}
		node, ok = target.(map[string]any)
		if !ok {
			return nil, false
		}
	}
	return nil, false
}

// flagType maps a property schema to a flag type. Null is dropped from a
// union, so an optional field keeps its type. Anything else that is not
// one scalar, or an array of one scalar, takes JSON.
func flagType(root, node map[string]any, depth int) (FlagType, bool) {
	if depth > maxRefDepth {
		return FlagJSON, false
	}
	node, ok := resolve(root, node, depth)
	if !ok {
		return FlagJSON, false
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		branches, ok := node[key].([]any)
		if !ok {
			continue
		}
		var only map[string]any
		for _, raw := range branches {
			branch, _ := raw.(map[string]any)
			if branch == nil {
				return FlagJSON, false
			}
			if resolved, ok := resolve(root, branch, depth+1); ok && resolved["type"] == "null" {
				continue
			}
			if only != nil {
				return FlagJSON, false
			}
			only = branch
		}
		if only == nil {
			return FlagJSON, false
		}
		return flagType(root, only, depth+1)
	}
	switch typ := scalarType(node); typ {
	case FlagString, FlagInteger, FlagNumber, FlagBoolean:
		return typ, false
	case "array":
		items, _ := node["items"].(map[string]any)
		if items == nil {
			return FlagJSON, false
		}
		elem, repeated := flagType(root, items, depth+1)
		if elem == FlagJSON || repeated {
			return FlagJSON, false
		}
		return elem, true
	}
	return FlagJSON, false
}

// scalarType returns the one non-null type of a node, or "".
func scalarType(node map[string]any) FlagType {
	var types []any
	switch typ := node["type"].(type) {
	case string:
		types = []any{typ}
	case []any:
		types = typ
	}
	var only FlagType
	for _, raw := range types {
		typ, _ := raw.(string)
		if typ == "null" {
			continue
		}
		if only != "" || typ == "" {
			return ""
		}
		only = FlagType(typ)
	}
	return only
}

// enumValues renders enum values for help. Strings stay bare.
func enumValues(node map[string]any) []string {
	values, _ := node["enum"].([]any)
	out := make([]string, 0, len(values))
	for _, value := range values {
		if s, ok := value.(string); ok {
			out = append(out, s)
			continue
		}
		raw, err := json.Marshal(value)
		if err != nil {
			continue
		}
		out = append(out, string(raw))
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
