package chatd

import (
	"strings"

	"charm.land/fantasy"

	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
)

// forkCLILongPromptExample is the quoting example of the guidance: one
// literal command whose single-quoted value holds a newline, backticks, a
// dollar sign and an apostrophe that ends the quote, escapes itself and
// opens a new quote.
const forkCLILongPromptExample = "coder tool spawn_agent --type general --title 'Fix the flaky test' " +
	"--prompt 'Fix TestWait in `wait_test.go`.\nIt'\\''s flaky when $CI is set. Do not change the API.'"

// forkCLIFileToolsLine is the line of DefaultSystemPrompt that tells the
// model to prefer file tools over shell commands. A CLI turn drops it.
const forkCLIFileToolsLine = "When workspace file tools are available, use read_file, edit_files, and write_file for reading and changing files instead of cat, sed, or shell redirection; use execute for searches, builds, tests, and other commands.\n"

// forkCLIRewrites returns the replacer of the flat tool text in the system
// messages of a CLI turn. Each old text is an exact copy of an upstream or
// fork prompt text, so a change there stops the rewrite and fails
// TestForkCLIPromptRewriteSources. The awareness of a limited root agent
// replaces workspaceAttachedAwareness at creation, so it is not rewritten.
func forkCLIRewrites(snap *forkCLISnapshot, shell forkCLIShellState) *strings.Replacer {
	attached := "This chat is attached to a workspace."
	worktree := " Relative paths in coder tool file tools resolve to the worktree."
	if shell == forkCLIShellReady && snap.permitsShell() {
		attached = "This chat is attached to a workspace, and bash runs in it."
		worktree = " bash starts in the worktree, and relative paths in coder tool file tools resolve to it."
	}
	return strings.NewReplacer(
		workspaceAttachedAwareness, attached,
		forkCLIFileToolsLine, "",
		subagentWorktreePaths, worktree,
	)
}

// forkCLIRewritePrompt returns the prompt with the replacer applied to the
// text parts of its system messages. It copies what it changes.
func forkCLIRewritePrompt(prompt []fantasy.Message, replacer *strings.Replacer) []fantasy.Message {
	out := make([]fantasy.Message, len(prompt))
	for i, message := range prompt {
		out[i] = message
		if message.Role != fantasy.MessageRoleSystem {
			continue
		}
		content := make([]fantasy.MessagePart, len(message.Content))
		for j, part := range message.Content {
			content[j] = part
			if text, ok := fantasy.AsMessagePart[fantasy.TextPart](part); ok {
				if rewritten := replacer.Replace(text.Text); rewritten != text.Text {
					text.Text = rewritten
					content[j] = text
				}
			}
		}
		out[i].Content = content
	}
	return out
}

// forkCLINoBridgePlatform names the platform of a workspace agent that has
// no tool bridge, from the operating_system of its row, when the turn has a
// shell, or returns "". Only a linux agent has the bridge, so only its
// scripts run `coder tool`. An empty value is an agent of unknown platform,
// and it keeps the text of a bridged agent.
func forkCLINoBridgePlatform(snap *forkCLISnapshot, shell forkCLIShellState, agentOS string) string {
	if shell != forkCLIShellReady || !snap.permitsShell() {
		return ""
	}
	switch agentOS {
	case "", "linux":
		return ""
	case "darwin":
		return "macOS"
	case "windows":
		return "Windows"
	default:
		return agentOS
	}
}

// forkCLIWithGuidance adds the CLI guidance of the turn to the prompt and
// to the compaction prompt, so the summarizer reads what the model reads,
// and rewrites the flat tool text of both. On an agent without the tool
// bridge, the bash tool of a turn with a shell says so too.
func forkCLIWithGuidance(env turnEnvironment, turn *forkCLITurn) turnEnvironment {
	if turn.snap == nil {
		return env
	}
	guidance, addendum := forkCLIGuidance(turn.snap, turn.shell, turn.agentOS)
	if guidance == "" {
		return env
	}
	if turn.note != "" {
		guidance += "\n" + turn.note
	}
	if platform := forkCLINoBridgePlatform(turn.snap, turn.shell, turn.agentOS); platform != "" {
		tools := make([]fantasy.AgentTool, len(env.Tools))
		for i, tool := range env.Tools {
			tools[i] = tool
			if bash, ok := tool.(*forkCLIBashTool); ok && !bash.restricted {
				noBridge := *bash
				noBridge.noBridge = platform
				tools[i] = &noBridge
			}
		}
		env.Tools = tools
	}
	replacer := forkCLIRewrites(turn.snap, turn.shell)
	insert := func(prompt []fantasy.Message) []fantasy.Message {
		prompt = forkCLIRewritePrompt(prompt, replacer)
		return chatprompt.InsertSystem(chatprompt.InsertSystem(prompt, guidance), addendum)
	}
	env.Prompt = insert(env.Prompt)
	if env.Compaction != nil {
		compaction := *env.Compaction
		compaction.Options.Messages = insert(compaction.Options.Messages)
		env.Compaction = &compaction
	}
	return env
}

// forkCLIGuidance returns the system text that teaches a CLI turn its
// projected tools, and the addendum of a turn without a shell. It reads
// only the snapshot and the server's shell state, and names a tool only
// when `coder tool list` would list it. On an agent whose platform has no
// tool bridge, a turn with a shell shows no `coder tool` inside a script
// and asks for one command per bash call, which the server runs. Both are
// empty when the turn has no bash tool.
func forkCLIGuidance(snap *forkCLISnapshot, shell forkCLIShellState, agentOS string) (guidance, addendum string) {
	var (
		bash, attach, control bool
		listed                = make(map[string]bool)
	)
	for _, tool := range forkCLIBridgeListed(snap) {
		listed[tool.Name] = true
	}
	for i, entry := range snap.catalog.Entries {
		switch entry.Disposition {
		case forkCLIShell:
			bash = true
		case forkCLINative:
			attach = true
		case forkCLIWorkspaceCLI, forkCLIStandaloneCLI:
			bash = true
		}
		if _, ok := snap.controlRoute(i); ok && listed[entry.Name] {
			control = true
		}
	}
	if !bash {
		return "", ""
	}
	hasShell := shell == forkCLIShellReady && snap.permitsShell()
	hasCLI := len(listed) > 0
	noBridge := forkCLINoBridgePlatform(snap, shell, agentOS)
	scripts := hasShell && noBridge == ""

	var b strings.Builder
	line := func(sentences ...string) {
		_, _ = b.WriteString(strings.Join(sentences, " "))
		_, _ = b.WriteString("\n")
	}
	_, _ = b.WriteString("<bash-and-coder-tool>\n")

	intro := []string{"Your tool is bash."}
	if attach {
		intro[0] = "Your tools are bash and attach_file."
	}
	intro = append(intro, "Every bash call needs a description: a few words that tell the user what the command does.")
	if hasShell {
		files := "read and search them"
		if listed[chattool.WriteFileToolName] || listed[chattool.EditFilesToolName] {
			files = "read, search and change them"
		}
		intro = append(intro, "bash runs in the workspace, so files are plain files: "+files+" with shell commands.")
	}
	if attach {
		intro = append(intro, "attach_file sends a workspace file to the user, or shows you an image a command rendered.")
		if scripts && listed[attachFileToolName] {
			intro = append(intro, "In a script, `coder tool attach_file --path <file>` does the same.")
		}
	}
	line(intro...)

	if hasCLI {
		line("Every other tool is a `coder tool` command.",
			"`coder tool list` lists the tools this call may use, and `coder tool <name> --help` shows the flags of one.",
			"A flag sets one input field, a repeated flag fills a list, and `--json '<object>'` sets the whole input.",
			"`--output json` prints the whole result.")
		line("Exit code 0 means the tool completed, 1 that it failed, was denied or canceled, or that its outcome is unknown, and 2 that the command or its input was wrong.",
			"After an unknown outcome, check whether the call took effect before you run it again.",
			"A wait that times out still completes, and its result says it timed out.")
		paths := []string{"Give file tools absolute paths."}
		if scripts {
			paths = append(paths, "A tool does not see a `cd` in the script.",
				"Only `--json` reads from the script: `--json @file` reads a file from the script's current directory, and `--json -` reads stdin.")
		}
		line(paths...)
		if noBridge != "" {
			line("This workspace agent runs on "+noBridge+", where `coder tool` does not work inside a script.",
				"Run one `coder tool` command per bash call, with nothing else in the command: inline flags or `--json '<object>'`, in the foreground, and no pipe, variable, `--json -` or `@file`.",
				"The server runs such a call.",
				"Shell commands without `coder tool` run as usual.")
		}

		mapping := "When any text names a tool, such as \"use read_file\" in a skill, in instructions or in a tool's help, run it as the `coder tool` command of that name."
		if listed["read_file"] {
			mapping = "When any text names a tool, such as \"use read_file\" in a skill, in instructions or in a tool's help, run it as `coder tool read_file --path <file>`."
		}
		notes := []string{"\"execute\" means a bash call"}
		if hasShell {
			notes = append(notes, "its run_in_background is async_after_ms 0")
		}
		if attach {
			notes = append(notes, "attach_file stays a tool of its own")
		}
		line(mapping, forkCLIJoinClauses(notes)+".")
	}

	if control {
		whole := []string{
			"Tools that ask, wait, change the workspace or act beyond this chat run only as a whole bash call: one literal coder tool command with inline flags, in the foreground.",
			"They include questions, plans, waits, workspaces, other chats, notifications and workflows.",
			"Such a call returns the tool's own result instead of an exit code.",
		}
		if scripts {
			whole = append(whole, "Other tools also run inside scripts and pipes.")
		}
		line(whole...)
		line("Put a long or multi-line value in single quotes. Newlines, backticks and `$` stay literal inside them, and an apostrophe is written `'\\''`.",
			"A whole call takes no heredoc, pipe or variable.")
		if listed[spawnAgentToolName] {
			line("This is one literal command:")
			line(forkCLILongPromptExample)
			line("To start several children at once, send several bash calls in one step.")
		}
	}

	if hasShell {
		line("Set async_after_ms and a command that runs longer moves to the background and returns its process ID. It keeps running.")
	}

	var common []string
	if hasShell && listed["process_output"] {
		common = append(common, "`coder tool process_output --process_id <id>` reads a process's output")
		if listed[waitForEventsToolName] {
			common = append(common, "`coder tool wait_for_events --process_ids <id>` wakes you when the process exits, so end your turn after it")
		} else {
			common = append(common, "no wake-up reaches this chat, so `coder tool process_output --process_id <id> --wait_timeout <duration>` waits for a process")
		}
	}
	if common = append(common, forkCLICommonCommands(listed)...); len(common) > 0 {
		line("Common ones: "+strings.Join(common, "; ")+".",
			"These run as written: skip `coder tool list` and --help for them, and use those only for a tool or flag not shown here.")
	}
	_, _ = b.WriteString("</bash-and-coder-tool>")

	if !hasShell && hasCLI {
		addendum = "This turn has no shell. A bash call runs only one literal `coder tool` command with inline flags: " +
			"no pipes, variables, `--json -` or `@file`, and no async_after_ms."
		var templates []string
		for _, command := range []struct{ tool, text string }{
			{"list_templates", "`coder tool list_templates --query <terms>`"},
			{"read_template", "`coder tool read_template --template_id <id>`"},
			{"create_workspace", "`coder tool create_workspace --template_id <id>`"},
		} {
			if listed[command.tool] {
				templates = append(templates, command.text)
			}
		}
		switch len(templates) {
		case 0:
		case 1:
			addendum += " " + templates[0] + " works without a workspace."
		default:
			addendum += " " + strings.Join(templates[:len(templates)-1], ", ") + " and " + templates[len(templates)-1] + " work without a workspace."
		}
		if shell == forkCLIShellDetached && listed[listWorkspacesToolName] && listed[requestWorkspaceToolName] {
			addendum += " " + forkWorkspaceReuseNote
		}
	}
	return b.String(), addendum
}

// forkCLICommonCommands returns the common commands of the guidance whose
// tools the turn lists and that need no shell. Each runs as written, with
// its placeholders filled.
func forkCLICommonCommands(listed map[string]bool) []string {
	var common []string
	add := func(tool, text string) {
		if listed[tool] {
			common = append(common, text)
		}
	}
	add(spawnAgentToolName, "`coder tool spawn_agent --type general --title <title> --prompt <task>` starts a child")
	add(waitAgentToolName, "`coder tool wait_agent --chat_id <id>` waits for a child's answer")
	add("ask_user_question", "`coder tool ask_user_question --json "+
		`'{"questions":[{"header":"<header>","question":"<question>","options":[{"label":"<option>"},{"label":"<option>"}]}]}'`+
		"` asks the user")
	add("todo_write", "`coder tool todo_write --json "+
		`'{"todos":[{"id":"1","content":"<text>","status":"in_progress"}]}'`+
		"` sets your todo list")
	add("read_skill", "`coder tool read_skill --name <skill>` reads a skill")
	add(recallToolName, "`coder tool recall_memory --query <question>` searches what the user and their agents said in earlier chats")
	add("propose_plan", "`coder tool propose_plan --path <file>` proposes your plan")
	add(workflowReportToolName, "`coder tool workflow_report --help` shows the report this step sends when it ends")
	return common
}

// forkCLIJoinClauses joins clauses as "a, b, and c".
func forkCLIJoinClauses(clauses []string) string {
	if len(clauses) < 2 {
		return strings.Join(clauses, "")
	}
	return strings.Join(clauses[:len(clauses)-1], ", ") + ", and " + clauses[len(clauses)-1]
}
