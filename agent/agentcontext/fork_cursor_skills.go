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
//
// The user-level convention ~/.cursor/skills follows the rule precedent
// (PRD 6.9): defaultBuiltinRoots already scans ~/.cursor/rules, so
// cursorSkillsBuiltinRoots adds ~/.cursor/skills as a built-in scan root
// behind the same gate. A nil callback keeps it out, so an unwired resolver
// behaves exactly like upstream.
//
// Precedence: the built-in roots sit between the user's sources and the
// working directory (manager.go scanRootsLocked), and deduplicateSkills
// keeps the first valid skill with a name. With the capability on, a
// ~/.cursor/skills skill outranks a same-named skill in the working
// directory, exactly as ~/.coder/skills always has, while a skill in a
// user source outranks the Cursor one. Within one scan root the container
// order still puts .cursor/skills last, after every upstream container.

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// cursorConfigDirEnv replaces the ~/.cursor directory, like CLAUDE_CONFIG_DIR
// replaces ~/.claude (fork_plugins.go). Cursor itself reads the variable, so
// its skill and rule trees move with it.
const cursorConfigDirEnv = "CURSOR_CONFIG_DIR"

// cursorConfigDirOverride is a process-wide hook that replaces the
// cursorConfigDirEnv lookup, so tests and embedders can point the user-level
// Cursor tree elsewhere without touching the environment. cursorConfigDir
// falls back to the environment when the hook returns an empty value.
var cursorConfigDirOverride = func() string { return os.Getenv(cursorConfigDirEnv) }

// cursorConfigDir returns the user-level Cursor directory: CURSOR_CONFIG_DIR
// when set, then $XDG_CONFIG_HOME/cursor on the platforms where Cursor honors
// the override (Linux and the BSDs), then the home-level .cursor directory.
// On macOS Cursor reads ~/.cursor directly and ignores XDG_CONFIG_HOME.
func cursorConfigDir() string {
	dir := ""
	if cursorConfigDirOverride != nil {
		dir = cursorConfigDirOverride()
	} else {
		dir = os.Getenv(cursorConfigDirEnv)
	}
	if dir = filepath.ToSlash(strings.TrimSpace(dir)); dir != "" {
		return dir
	}
	if xdg := filepath.ToSlash(strings.TrimSpace(xdgConfigHome())); xdg != "" {
		return xdg + "/cursor"
	}
	return "~/.cursor"
}

// xdgConfigHome returns XDG_CONFIG_HOME, or "" where the override does not
// apply: on Windows the XDG basedir spec does not apply, and Cursor's docs
// scope XDG_CONFIG_HOME to Linux and the BSDs, so on macOS Cursor reads the
// home-level directory.
func xdgConfigHome() string {
	switch runtime.GOOS {
	case "windows", "darwin":
		return ""
	}
	return os.Getenv("XDG_CONFIG_HOME")
}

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

// cursorSkillsBuiltinRoots returns the user-level scan roots that hold
// Cursor skills, or nil while the server's fork-cursor-skills capability is
// off. It follows the ~/.cursor/rules precedent: ~/.cursor/skills is the
// user-level skill directory Cursor itself reads, and a built-in root keeps
// it in the resolver's deduplication order, ahead of the working directory
// like ~/.coder/skills.
func cursorSkillsBuiltinRoots(advertised func() bool) []string {
	if advertised == nil || !advertised() {
		return nil
	}
	return []string{cursorConfigDir() + "/skills"}
}

// cursorSkillsAdvertised reports whether the server's fork-cursor-skills
// push-response capability is on. A nil callback keeps discovery to the
// upstream containers, so an unwired resolver (tests, or an embedder that
// never learned the option) behaves exactly like upstream.
func (r *Resolver) cursorSkillsAdvertised() bool {
	return r.CursorSkillsAdvertised != nil && r.CursorSkillsAdvertised()
}
