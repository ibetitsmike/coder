package agentcontext

// This file is fork code: it adds the Cursor skill container .cursor/skills
// to workspace skill discovery behind the fork-cursor-skills experiment
// (pstack adapter row 29). pstack skills install themselves into the Cursor
// conventions, so a workspace that already carries .cursor/skills works
// without copying the skills into ~/.coder/skills.
//
// The container joins the others at the lowest precedence, after the last
// upstream container of a scan root. skillContainersFor walks the container
// list per scan root before deduplication, and deduplicateSkills keeps the
// first valid skill with a name, so a skill that exists under skills/,
// .agents/skills, .claude/skills or .codex/skills of the same root keeps
// winning over its .cursor/skills twin, exactly as it does over the
// same-named skill of a later scan root.

import "path/filepath"

// forkSkillContainerRelPath is the Cursor skill container relative to a
// scan root. Keep the basename in sync with the adapter page:
// docs/fork/pstack-adapter.md documents the path this gate enables.
var forkSkillContainerRelPath = filepath.Join(".cursor", "skills")

// forkSkillContainerRelPaths lists the fork-only skill containers of
// rootPath unconditionally, so the watcher covers .cursor/skills whether or
// not the fork-cursor-skills capability is on: a flip re-resolves through
// the capability check at the emission site, and a container created while
// the capability was off fires on the parent watch (fork_resolve_cache.go).
// The resolver gates emission instead, like splitScopedRules gates
// glob-scoped rules.
func forkSkillContainerRelPaths(_ string) []string {
	return []string{forkSkillContainerRelPath}
}

// isForkSkillContainer reports whether container is the .cursor/skills
// container of rootPath. The resolver skips it while the server's
// fork-cursor-skills push-response capability is off.
func isForkSkillContainer(rootPath, container string) bool {
	return container == filepath.Join(rootPath, forkSkillContainerRelPath)
}

// cursorSkillsAdvertised reports whether the server's fork-cursor-skills
// push-response capability is on. A nil callback keeps discovery to the
// upstream containers, so an unwired resolver (tests, or an embedder that
// never learned the option) behaves exactly like upstream.
func (r *Resolver) cursorSkillsAdvertised() bool {
	return r.CursorSkillsAdvertised != nil && r.CursorSkillsAdvertised()
}
