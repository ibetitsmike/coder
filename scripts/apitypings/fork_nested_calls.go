package main

import (
	"fmt"

	"github.com/coder/guts"
	"github.com/coder/guts/bindings"
)

// NestedCallRawJSON maps the raw JSON fields of the nested call types to
// unknown. They hold the input and output of any tool, so the generated
// Record<string, string> is wrong for almost every value. A missing type or
// field fails the generation, so a rename cannot skip the override. Like
// WorkflowRunRawJSON, it stands down for the small packages of
// TestGeneration, which hold no codersdk interface.
func NestedCallRawJSON(ts *guts.Typescript) {
	if !hasCodersdkInterface(ts) {
		return
	}
	unknown := bindings.KeywordUnknown
	for typeName, fieldName := range map[string]string{
		"ChatNestedCall": "input",
		"ForkCLIContent": "json",
	} {
		node, ok := ts.Node(typeName)
		if !ok {
			panic(fmt.Sprintf("nested call type %q was not generated", typeName))
		}
		iface, ok := node.(*bindings.Interface)
		if !ok {
			panic(fmt.Sprintf("nested call type %q is not an interface", typeName))
		}
		found := false
		for _, field := range iface.Fields {
			if field.Name == fieldName {
				field.Type = &unknown
				found = true
			}
		}
		if !found {
			panic(fmt.Sprintf("nested call field %q.%s was not generated", typeName, fieldName))
		}
	}
}
