package main

import "strings"

// forkSkipPage reports whether a page is fork-internal documentation.
// The fork keeps its docs under docs/fork, deliberately absent from the
// public docs sidebar, so the sidebar page check skips that subtree.
func forkSkipPage(page string) bool {
	return strings.HasPrefix(page, "fork/")
}
