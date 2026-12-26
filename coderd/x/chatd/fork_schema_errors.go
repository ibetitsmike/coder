package chatd

// This file is fork code: the text of a `coder tool` call whose input does
// not match the schema of a built-in tool.

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/coder/coder/v2/coderd/x/chatd/toolschema"
)

// The bounds keep the text below the 1024 bytes that the journal stores.
const (
	forkSchemaMaxFaults     = 3
	forkSchemaMaxFaultBytes = 240
	forkSchemaMaxListBytes  = 160
	// An array or object is walked until it has this many faults, so many
	// wrong items cost no more than the first ones.
	forkSchemaMaxWalkFaults = 100
)

// forkSchemaErrorText says which fields of input do not match the schema of
// built-in tool name and what the schema expects of them. It is made of the
// schema only. The input can hold a secret, in a field name too, and the
// validator quotes it, so the text has no value or unknown name of the input
// and nothing of the validator. The caller has found that input does not
// match. When no fault is found, the text names none.
func forkSchemaErrorText(env turnEnvironment, name string, input []byte) string {
	text := name + " input does not match its schema"
	var faults []string
	var stopped bool
	for _, tool := range env.Tools {
		if info := tool.Info(); info.Name == name {
			faults, stopped = forkSchemaInputFaults(info.Parameters, info.Required, input)
			break
		}
	}
	more := len(faults) - forkSchemaMaxFaults
	if more > 0 {
		faults = faults[:forkSchemaMaxFaults]
	}
	switch {
	case stopped:
		faults = append(faults, "and more")
	case more > 0:
		faults = append(faults, fmt.Sprintf("and %d more", more))
	}
	if len(faults) > 0 {
		text += ": " + strings.Join(faults, "; ")
	}
	return text + "; run coder tool " + name + " --help"
}

// forkSchemaInputFaults checks input as validateBuiltinToolInput does. It
// reports whether the walk stopped early, so that there can be more faults.
func forkSchemaInputFaults(properties map[string]any, required []string, input []byte) (texts []string, stopped bool) {
	schema := &jsonschema.Schema{Type: "object", Required: required}
	var value any
	raw, err := json.Marshal(properties)
	if err != nil || json.Unmarshal(raw, &schema.Properties) != nil || json.Unmarshal(input, &value) != nil {
		return nil, false
	}
	normalizeToolMapSchemas(schema)
	// The decoded value has a repeated field once, so only this check sees it.
	if err := toolschema.ValidateUnambiguous(properties, input); err != nil && strings.HasPrefix(err.Error(), "input repeats the key ") {
		texts = append(texts, "a field is repeated")
	}
	faults := forkSchemaFaults(schema, value, "")
	seen := map[string]bool{}
	for _, fault := range faults {
		if text := fault.String(); !seen[text] {
			seen[text] = true
			texts = append(texts, text)
		}
	}
	return texts, len(faults) >= forkSchemaMaxWalkFaults
}

// forkSchemaFault is one field that does not match. path holds only names of
// the schema, indexes, and * for an entry of a map, whose name is input.
type forkSchemaFault struct {
	path, text string
	// accepted, when set, is the list of values that follows text.
	accepted []string
}

func (f forkSchemaFault) String() string {
	subject := f.path
	if subject == "" {
		subject = "the input"
	}
	out := subject + " " + f.text
	if len(f.accepted) > 0 {
		out += " " + forkSchemaList(f.accepted)
	}
	if len(out) <= forkSchemaMaxFaultBytes {
		return out
	}
	cut := forkSchemaMaxFaultBytes
	for !utf8.RuneStart(out[cut]) {
		cut--
	}
	return out[:cut] + "..."
}

// forkSchemaList joins values until they fill forkSchemaMaxListBytes.
func forkSchemaList(values []string) string {
	out := values[0]
	for i, value := range values[1:] {
		if len(out)+len(value) > forkSchemaMaxListBytes {
			return fmt.Sprintf("%s and %d more", out, len(values)-i-1)
		}
		out += ", " + value
	}
	return out
}

// forkSchemaFaults covers the keywords that built-in tools use. A keyword it
// does not know gives no fault.
func forkSchemaFaults(schema *jsonschema.Schema, value any, path string) []forkSchemaFault {
	if schema == nil {
		return nil
	}
	types := schema.Types
	if schema.Type != "" {
		types = []string{schema.Type}
	}
	if len(types) > 0 && !slices.ContainsFunc(types, func(typ string) bool { return forkSchemaIsType(typ, value) }) {
		names := make([]string, len(types))
		for i, typ := range types {
			names[i] = forkSchemaTypeNames[typ]
		}
		return []forkSchemaFault{{path: path, text: "must be " + strings.Join(names, " or ")}}
	}
	var faults []forkSchemaFault
	add := func(format string, limit any) {
		faults = append(faults, forkSchemaFault{path: path, text: fmt.Sprintf(format, limit)})
	}
	enum, enumText := schema.Enum, "must be one of"
	if schema.Const != nil {
		enum, enumText = []any{*schema.Const}, "must be"
	}
	if len(enum) > 0 && !slices.ContainsFunc(enum, func(want any) bool { return reflect.DeepEqual(want, value) }) {
		fault := forkSchemaFault{path: path, text: enumText}
		for _, want := range enum {
			fault.accepted = append(fault.accepted, fmt.Sprint(want))
		}
		faults = append(faults, fault)
	}
	switch value := value.(type) {
	case float64:
		if schema.Minimum != nil && value < *schema.Minimum {
			add("must be at least %v", *schema.Minimum)
		}
		if schema.Maximum != nil && value > *schema.Maximum {
			add("must be at most %v", *schema.Maximum)
		}
	case []any:
		if schema.MinItems != nil && len(value) < *schema.MinItems {
			add("must have %v or more items", *schema.MinItems)
		}
		if schema.MaxItems != nil && len(value) > *schema.MaxItems {
			add("must have %v or fewer items", *schema.MaxItems)
		}
		for i, item := range value {
			if len(faults) >= forkSchemaMaxWalkFaults {
				break
			}
			faults = append(faults, forkSchemaFaults(schema.Items, item, fmt.Sprintf("%s[%d]", path, i))...)
		}
	case map[string]any:
		faults = append(faults, forkSchemaObjectFaults(schema, value, path)...)
	}
	return append(faults, forkSchemaUnionFaults(schema.AnyOf, value, path)...)
}

func forkSchemaObjectFaults(schema *jsonschema.Schema, value map[string]any, path string) []forkSchemaFault {
	join := func(name string) string { return strings.TrimPrefix(path+"."+name, ".") }
	var faults []forkSchemaFault
	for _, name := range schema.Required {
		if _, ok := value[name]; !ok {
			faults = append(faults, forkSchemaFault{path: join(name), text: "is required"})
		}
	}
	known := slices.Sorted(maps.Keys(schema.Properties))
	additional := schema.AdditionalProperties
	refused := additional != nil && additional.Not != nil // The schema false.
	// An allowed unknown field is no fault, but it can be the misspelled name
	// of a missing one. A branch of a union has no type and knows only some
	// of the fields.
	refused = refused || (additional == nil && len(faults) > 0 && schema.Type == "object")
	unknown := false
	for _, key := range slices.Sorted(maps.Keys(value)) {
		if len(faults) >= forkSchemaMaxWalkFaults {
			break
		}
		if property, ok := schema.Properties[key]; ok {
			faults = append(faults, forkSchemaFaults(property, value[key], join(key))...)
			continue
		}
		if i := slices.IndexFunc(known, func(name string) bool { return strings.EqualFold(name, key) }); i >= 0 {
			faults = append(faults, forkSchemaFault{path: join(known[i]), text: "is spelled in another case"})
			continue
		}
		if refused {
			unknown = true
			continue
		}
		faults = append(faults, forkSchemaFaults(additional, value[key], join("*"))...)
	}
	if unknown {
		fault := forkSchemaFault{path: path, text: "has an unknown field, the known fields are", accepted: known}
		if len(known) == 0 {
			fault.text = "has an unknown field and takes none"
		}
		faults = append(faults, fault)
	}
	return faults
}

// forkSchemaUnionFaults returns the faults of the branch that fits value
// best. Branches that fit equally well with one fault each give one fault:
// the accepted values of all when they differ only in those, as for a kind,
// and otherwise the faults joined by or.
func forkSchemaUnionFaults(branches []*jsonschema.Schema, value any, path string) []forkSchemaFault {
	var best []forkSchemaFault
	for i, branch := range branches {
		faults := forkSchemaFaults(branch, value, path)
		switch {
		case len(faults) == 0:
			return nil
		case i == 0 || len(faults) < len(best):
			best = faults
		case len(faults) > len(best):
		case len(faults) == 1 && best[0].path == faults[0].path && best[0].text == faults[0].text && len(faults[0].accepted) > 0:
			best[0].accepted = append(best[0].accepted, faults[0].accepted...)
		case len(faults) == 1:
			best = []forkSchemaFault{{path: best[0].String() + ",", text: "or " + faults[0].String()}}
		default:
			best = []forkSchemaFault{{path: path, text: "matches none of its accepted forms"}}
		}
	}
	return best
}

var forkSchemaTypeNames = map[string]string{
	"string": "a string", "integer": "an integer", "number": "a number", "boolean": "a boolean",
	"array": "an array", "object": "an object", "null": "null",
}

func forkSchemaIsType(typ string, value any) bool {
	switch value := value.(type) {
	case nil:
		return typ == "null"
	case string:
		return typ == "string"
	case bool:
		return typ == "boolean"
	case float64:
		return typ == "number" || (typ == "integer" && value == math.Trunc(value))
	case []any:
		return typ == "array"
	default:
		return typ == "object"
	}
}
