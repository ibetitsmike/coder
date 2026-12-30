package chatd

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclicommand"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli"
)

// forkCLILongPrompt is the prompt that forkCLILongPromptExample passes.
const forkCLILongPrompt = "Fix TestWait in `wait_test.go`.\nIt's flaky when $CI is set. Do not change the API."

// forkCLIGuidanceMaxBytes bounds the guidance and its addendum.
const forkCLIGuidanceMaxBytes = 6000

// forkCLIGuidanceCommand matches a coder tool command of the guidance.
var forkCLIGuidanceCommand = regexp.MustCompile("`(coder tool [^`]*)`")

// TestForkCLIPromptGuidance builds the real turns of root chats, root
// agents, plan mode, delegated children and workflow steps, in each shell
// state. Every coder tool command the guidance shows parses, names a tool
// `coder tool list` lists, validates against the tool's schema and is
// admitted by the turn, so the model can run each one as written.
//
//nolint:paralleltest,tparallel // The subtests spawn children onto one shared root, so they run in sequence.
func TestForkCLIPromptGuidance(t *testing.T) {
	t.Parallel()
	f := newAgentDefinitionsFixture(t,
		codersdk.Experiments{codersdk.ExperimentForkAgentDefinitions, codersdk.ExperimentForkWorkflows, codersdk.ExperimentForkWorkspaceReuse},
		func(database.ChatModelConfig) map[string]string { return nil },
		withInternalTestServerTransportFactory(&aibridgeTestFactory{}))
	ctx := chatdTestContext(t)
	for name, content := range map[string]string{
		"no-shell": "name: no-shell\ndisallowed_tools: [execute]",
		"readonly": "name: readonly\nreadonly: true",
	} {
		_, err := f.fdb.InsertUserAgentDefinition(ctx, forkdb.InsertUserAgentDefinitionParams{
			OrganizationID: f.root.OrganizationID,
			UserID:         f.root.OwnerID,
			Name:           name,
			Content:        agentDefinitionMarkdown(content, "ROOT-"+name),
		})
		require.NoError(t, err)
	}
	rootChat := func(t *testing.T, agentType string, attached bool, plan bool) database.Chat {
		t.Helper()
		opts := CreateOptions{
			OrganizationID:     f.root.OrganizationID,
			OwnerID:            f.root.OwnerID,
			Title:              "guidance",
			ModelConfigID:      f.root.LastModelConfigID,
			InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("hello")},
		}
		if attached {
			opts.WorkspaceID, opts.BuildID, opts.AgentID = f.root.WorkspaceID, f.root.BuildID, f.root.AgentID
		}
		if plan {
			opts.PlanMode = database.NullChatPlanMode{ChatPlanMode: database.ChatPlanModePlan, Valid: true}
		}
		if agentType != "" {
			agent, err := f.server.ResolveRootAgent(ctx, RootAgentOptions{
				OwnerID:        f.root.OwnerID,
				OrganizationID: f.root.OrganizationID,
				AgentType:      agentType,
				ModelConfigID:  f.root.LastModelConfigID,
			})
			require.NoError(t, err)
			opts.RootAgent = &agent
		}
		chat, err := f.server.CreateChat(ctx, opts)
		require.NoError(t, err)
		chat, err = f.db.GetChatByID(ctx, chat.ID)
		require.NoError(t, err)
		return chat
	}
	child := func(t *testing.T, agentType string) database.Chat {
		t.Helper()
		chat, err := f.spawn(t, spawnAgentArgs{Type: agentType})
		require.NoError(t, err)
		return chat
	}
	step := func(t *testing.T, stepType string) database.Chat {
		t.Helper()
		runID := uuid.New()
		chat, _, err := createWorkflowStepChat(ctx, f.server, f.root, f.root.LastModelConfigID, runID,
			workflowStepID(runID, "k", 0), stepSpec{Prompt: "inspect the repo", Type: stepType})
		require.NoError(t, err)
		return chat
	}
	cases := []struct {
		name string
		chat func(*testing.T) database.Chat
		// want are tools whose commands the guidance shows in every shell
		// state.
		want []string
		// noShell are tools whose commands the guidance shows when the
		// shell is not ready.
		noShell []string
		// ready are tools whose commands the guidance shows when the
		// shell is ready.
		ready []string
	}{
		{
			name: "AttachedRoot", chat: func(*testing.T) database.Chat { return f.root },
			want: []string{"read_file", spawnAgentToolName, waitAgentToolName}, ready: []string{attachFileToolName},
		},
		{
			name: "DetachedRoot", chat: func(t *testing.T) database.Chat { return rootChat(t, "", false, false) },
			want: []string{spawnAgentToolName}, noShell: []string{"list_templates", "read_template"},
		},
		{
			name: "PlanModeRoot", chat: func(t *testing.T) database.Chat { return rootChat(t, "", true, true) },
			want: []string{"propose_plan"},
		},
		{name: "NoShellRootAgent", chat: func(t *testing.T) database.Chat { return rootChat(t, "no-shell", true, false) }},
		{name: "ReadonlyRootAgent", chat: func(t *testing.T) database.Chat { return rootChat(t, "readonly", false, false) }},
		{
			name: "GeneralChild", chat: func(t *testing.T) database.Chat { return child(t, subagentTypeGeneral) },
			want: []string{"read_file"},
		},
		{
			name: "ExploreChild", chat: func(t *testing.T) database.Chat { return child(t, subagentTypeExplore) },
			want: []string{"read_file"},
		},
		{
			name: "WorkflowStep", chat: func(t *testing.T) database.Chat { return step(t, subagentTypeGeneral) },
			want: []string{workflowReportToolName},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chat := tc.chat(t)
			messages, err := f.db.GetChatMessagesByChatID(ctx, database.GetChatMessagesByChatIDParams{ChatID: chat.ID})
			require.NoError(t, err)
			env, err := f.server.buildTurnEnvironment(ctx, generationPrepareInput{Chat: chat, Messages: messages})
			require.NoError(t, err)
			t.Cleanup(env.Close)
			snap, err := (&forkCLIDispatcher{
				Env:      env,
				Classify: forkCLIClassifyTool,
				Logger:   slogtest.Make(t, &slogtest.Options{IgnoreErrors: true}),
			}).snapshot()
			require.NoError(t, err)
			for _, shell := range []forkCLIShellState{forkCLIShellReady, forkCLIShellStopped, forkCLIShellDetached} {
				bridged, bridgedAddendum := forkCLIGuidance(snap, shell, "")
				for _, agentOS := range []string{"linux", "darwin", "windows", ""} {
					guidance, addendum := forkCLIGuidance(snap, shell, agentOS)
					require.NotEmpty(t, guidance, "every turn of these chats has bash")
					if agentOS == "linux" || agentOS == "" || shell != forkCLIShellReady || !snap.permitsShell() {
						require.Equal(t, bridged, guidance, "%s, shell %v", agentOS, shell)
						require.Equal(t, bridgedAddendum, addendum, "%s, shell %v", agentOS, shell)
					}
					requireForkCLIGuidanceRuns(t, env, snap, shell, agentOS, guidance, addendum)
					for _, tool := range tc.want {
						require.Contains(t, guidance+addendum, "coder tool "+tool+" ", "%s, %s, shell %v", tool, agentOS, shell)
					}
					for _, tool := range tc.noShell {
						if shell != forkCLIShellReady {
							require.Contains(t, addendum, "coder tool "+tool+" ", "%s, %s, shell %v", tool, agentOS, shell)
						}
					}
					for _, tool := range tc.ready {
						if shell == forkCLIShellReady && (agentOS == "linux" || agentOS == "") {
							require.Contains(t, guidance, "coder tool "+tool+" ", "%s, %s, shell %v", tool, agentOS, shell)
						}
					}
					if tc.name == "AttachedRoot" && agentOS == "darwin" && shell == forkCLIShellReady {
						t.Logf("darwin guidance:\n%s", guidance)
					}
					t.Logf("%s, shell %v: %d bytes", agentOS, shell, len(guidance)+len(addendum))
				}
			}
		})
	}
}

// requireForkCLIGuidanceRuns checks that every coder tool command of the
// guidance runs in the turn as written, with its placeholders filled.
func requireForkCLIGuidanceRuns(t *testing.T, env turnEnvironment, snap *forkCLISnapshot, shell forkCLIShellState, agentOS, guidance, addendum string) {
	t.Helper()
	listed := make(map[string]bool)
	var names []string
	for _, tool := range forkCLIBridgeListed(snap) {
		listed[tool.Name] = true
		names = append(names, tool.Name)
	}
	sort.Strings(names)
	hasShell := shell == forkCLIShellReady && snap.permitsShell()
	noBridge := forkCLINoBridgePlatform(snap, shell, agentOS) != ""
	scripts := hasShell && !noBridge
	text := guidance + "\n" + addendum
	require.Less(t, len(text), forkCLIGuidanceMaxBytes)
	require.Equal(t, scripts, strings.Contains(guidance, "does not see a `cd`"))
	require.Equal(t, hasShell && !scripts && len(names) > 0, strings.Contains(guidance, "one `coder tool` command per bash call"))
	if !scripts {
		for _, script := range []string{"`--json @file`", "reads stdin", "inside scripts and pipes"} {
			require.NotContains(t, text, script, "%s, shell %v", agentOS, shell)
		}
	}
	require.Equal(t, !hasShell && len(names) > 0, addendum != "")

	matches := forkCLIGuidanceCommand.FindAllStringSubmatch(text, -1)
	require.NotEmpty(t, matches)
	commands := make([]string, 0, len(matches)+1)
	for _, match := range matches {
		commands = append(commands, forkCLIFillPlaceholders(t, match[1], names))
	}
	if strings.Contains(guidance, forkCLILongPromptExample) {
		require.True(t, listed[spawnAgentToolName])
		require.Contains(t, guidance, "send several bash calls in one step")
		commands = append(commands, forkCLILongPromptExample)
	} else {
		require.False(t, listed[spawnAgentToolName], "spawn_agent is listed but the quoting example is missing")
		require.NotContains(t, guidance, "send several bash calls in one step")
	}
	for _, tool := range []string{
		"process_output", "wait_for_events", spawnAgentToolName, waitAgentToolName,
		"ask_user_question", "todo_write", "read_skill", "propose_plan", workflowReportToolName, attachFileToolName,
	} {
		shown := strings.Contains(text, "`coder tool "+tool+" ")
		want := listed[tool]
		if tool == "process_output" || tool == "wait_for_events" {
			want = want && hasShell && listed["process_output"]
		}
		if tool == attachFileToolName {
			want = want && scripts
		}
		require.Equal(t, want, shown, "%s, %s, shell %v", tool, agentOS, shell)
	}

	for _, command := range commands {
		call, err := forkCLICheckCommand(env, snap, shell, command)
		require.NoError(t, err, "shell %v", shell)
		if noBridge {
			decision := snap.admitShell(shell, forkCLIShellInput{Command: command, Description: "test"})
			require.NotEqual(t, forkCLIForegroundScript, decision.Kind, "%s runs in a script on %s", command, agentOS)
		}
		if command == forkCLILongPromptExample {
			var input spawnAgentArgs
			require.NoError(t, json.Unmarshal(call.Input, &input))
			require.Equal(t, forkCLILongPrompt, input.Prompt)
			require.Equal(t, "Fix the flaky test", input.Title)
		}
	}
}

// forkCLICheckCommand checks that a coder tool command runs in the turn as
// written: it parses, the turn admits it, a discovery command is answered
// as discovery, and a tool call names a listed tool and validates against
// the tool's schema. It returns the parsed call of a tool invocation.
func forkCLICheckCommand(env turnEnvironment, snap *forkCLISnapshot, shell forkCLIShellState, command string) (forktoolcli.Call, error) {
	invocation, err := forkclicommand.ParseInvocation(command)
	if err != nil {
		return forktoolcli.Call{}, xerrors.Errorf("%s: parse: %w", command, err)
	}
	decision := snap.admitShell(shell, forkCLIShellInput{Command: command, Description: "test"})
	if decision.Kind == forkCLIForegroundRejected {
		return forktoolcli.Call{}, xerrors.Errorf("%s: refused: %v", command, decision.Refusal)
	}
	if invocation.Kind != forktoolcli.KindTool {
		if decision.Kind != forkCLIForegroundDiscovery {
			return forktoolcli.Call{}, xerrors.Errorf("%s: admitted as %v, not discovery", command, decision.Kind)
		}
		return forktoolcli.Call{}, nil
	}
	if !slices.ContainsFunc(forkCLIBridgeListed(snap), func(tool forkclitool.ToolSummary) bool { return tool.Name == invocation.Tool }) {
		return forktoolcli.Call{}, xerrors.Errorf("%s: %s is not listed", command, invocation.Tool)
	}
	schema, err := forkCLIInputSchema(forkCLIEntriesByName(snap.catalog)[invocation.Tool].Tool)
	if err != nil {
		return forktoolcli.Call{}, xerrors.Errorf("%s: schema: %w", command, err)
	}
	call, err := forkclicommand.ParseCall(schema, invocation)
	if err != nil {
		return forktoolcli.Call{}, xerrors.Errorf("%s: parse call: %w", command, err)
	}
	if call.Help {
		return call, nil
	}
	if err := validateBuiltinToolInput(env, invocation.Tool, call.Input); err != nil {
		return forktoolcli.Call{}, xerrors.Errorf("%s: validate: %w", command, err)
	}
	return call, nil
}

// forkCLIFillPlaceholders fills the placeholders of a command of the
// guidance. A placeholder it does not know fails the test.
func forkCLIFillPlaceholders(t *testing.T, command string, listed []string) string {
	t.Helper()
	samples := map[string][]string{
		"<id>":       {uuid.NewString()},
		"<file>":     {"/home/coder/plan.md"},
		"<duration>": {"30s"},
		"<title>":    {"Fix"},
		"<task>":     {"Fix-the-test"},
		"<header>":   {"Scope"},
		"<question>": {"Which?"},
		"<option>":   {"Yes", "No"},
		"<text>":     {"Write-tests"},
		"<skill>":    {"deslop"},
		"<terms>":    {"go"},
	}
	if len(listed) > 0 {
		samples["<name>"] = []string{listed[0]}
	}
	seen := make(map[string]int)
	return regexp.MustCompile(`<[a-z_]+>`).ReplaceAllStringFunc(command, func(placeholder string) string {
		values, ok := samples[placeholder]
		require.True(t, ok, "unknown placeholder %s in %s", placeholder, command)
		value := values[seen[placeholder]%len(values)]
		seen[placeholder]++
		return value
	})
}

// TestForkCLIDocsCommands checks that every coder tool command of the user
// docs runs as written, with its placeholders filled, in the turn of an
// attached root chat with a ready shell or of a root chat without a
// workspace.
func TestForkCLIDocsCommands(t *testing.T) {
	t.Parallel()
	doc, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "fork", "cli-tools.md"))
	require.NoError(t, err)
	matches := forkCLIGuidanceCommand.FindAllStringSubmatch(string(doc), -1)
	require.GreaterOrEqual(t, len(matches), 15, "the docs show the common commands")

	f := newAgentDefinitionsFixture(t,
		codersdk.Experiments{codersdk.ExperimentForkAgentDefinitions, codersdk.ExperimentForkWorkflows, codersdk.ExperimentForkChatWakeups},
		func(database.ChatModelConfig) map[string]string { return nil },
		withInternalTestServerTransportFactory(&aibridgeTestFactory{}))
	ctx := chatdTestContext(t)
	detached, err := f.server.CreateChat(ctx, CreateOptions{
		OrganizationID:     f.root.OrganizationID,
		OwnerID:            f.root.OwnerID,
		Title:              "docs",
		ModelConfigID:      f.root.LastModelConfigID,
		InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("hello")},
	})
	require.NoError(t, err)
	detached, err = f.db.GetChatByID(ctx, detached.ID)
	require.NoError(t, err)

	type turn struct {
		env   turnEnvironment
		snap  *forkCLISnapshot
		shell forkCLIShellState
		names []string
	}
	var turns []turn
	for _, tc := range []struct {
		chat  database.Chat
		shell forkCLIShellState
	}{{f.root, forkCLIShellReady}, {detached, forkCLIShellDetached}} {
		messages, err := f.db.GetChatMessagesByChatID(ctx, database.GetChatMessagesByChatIDParams{ChatID: tc.chat.ID})
		require.NoError(t, err)
		env, err := f.server.buildTurnEnvironment(ctx, generationPrepareInput{Chat: tc.chat, Messages: messages})
		require.NoError(t, err)
		t.Cleanup(env.Close)
		snap, err := (&forkCLIDispatcher{
			Env:      env,
			Classify: forkCLIClassifyTool,
			Logger:   slogtest.Make(t, &slogtest.Options{IgnoreErrors: true}),
		}).snapshot()
		require.NoError(t, err)
		var names []string
		for _, tool := range forkCLIBridgeListed(snap) {
			names = append(names, tool.Name)
		}
		sort.Strings(names)
		turns = append(turns, turn{env: env, snap: snap, shell: tc.shell, names: names})
	}

	for _, match := range matches {
		var failures []string
		for _, turn := range turns {
			command := forkCLIFillPlaceholders(t, match[1], turn.names)
			_, err := forkCLICheckCommand(turn.env, turn.snap, turn.shell, command)
			if err == nil {
				failures = nil
				break
			}
			failures = append(failures, fmt.Sprintf("shell %v: %v", turn.shell, err))
		}
		require.Empty(t, failures, "%s runs in no turn", match[1])
	}
}

// TestForkCLIPromptLongExampleBash runs the quoting example in bash and
// checks that bash passes the words that the literal parser reads.
func TestForkCLIPromptLongExampleBash(t *testing.T) {
	t.Parallel()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not installed")
	}
	out, err := exec.Command(bash, "-c", `coder() { printf '%s\0' "$@"; }; `+forkCLILongPromptExample).Output() //nolint:gosec // The command is a constant.
	require.NoError(t, err)
	got := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	want, err := forkclicommand.Parse(forkCLILongPromptExample)
	require.NoError(t, err)
	require.Equal(t, want, got[1:])
	require.Equal(t, "tool", got[0])
	require.Equal(t, forkCLILongPrompt, got[len(got)-1])
}

// TestForkCLIPromptWithGuidance checks that the guidance goes into the
// prompt and into the compaction prompt, that a turn without a snapshot
// keeps its prompt, and that only a ready shell on an agent without the
// tool bridge changes the bash description.
func TestForkCLIPromptWithGuidance(t *testing.T) {
	t.Parallel()
	f := newAgentDefinitionsFixture(t, codersdk.Experiments{codersdk.ExperimentForkAgentDefinitions},
		func(database.ChatModelConfig) map[string]string { return nil },
		withInternalTestServerTransportFactory(&aibridgeTestFactory{}))
	ctx := chatdTestContext(t)
	messages, err := f.db.GetChatMessagesByChatID(ctx, database.GetChatMessagesByChatIDParams{ChatID: f.root.ID})
	require.NoError(t, err)
	env, err := f.server.buildTurnEnvironment(ctx, generationPrepareInput{Chat: f.root, Messages: messages})
	require.NoError(t, err)
	t.Cleanup(env.Close)
	snap, err := (&forkCLIDispatcher{Env: env, Classify: forkCLIClassifyTool}).snapshot()
	require.NoError(t, err)

	compaction := &generationCompaction{Options: chatloop.GenerateCompactionOptions{Messages: env.Prompt}}
	env.Compaction = compaction
	prompt := env.Prompt

	same := forkCLIWithGuidance(env, &forkCLITurn{})
	require.Equal(t, prompt, same.Prompt)
	require.Same(t, compaction, same.Compaction)

	got := forkCLIWithGuidance(env, &forkCLITurn{snap: snap, shell: forkCLIShellStopped})
	guidance, addendum := forkCLIGuidance(snap, forkCLIShellStopped, "")
	require.NotEmpty(t, addendum)
	require.Contains(t, forkCLISystemText(prompt), workspaceAttachedAwareness)
	for _, messages := range [][]fantasy.Message{got.Prompt, got.Compaction.Options.Messages} {
		text := forkCLISystemText(messages)
		require.Contains(t, text, guidance)
		require.Contains(t, text, addendum)
		require.NotContains(t, text, workspaceAttachedAwareness)
		require.Contains(t, text, "This chat is attached to a workspace.")
	}
	ready := forkCLIWithGuidance(env, &forkCLITurn{snap: snap, shell: forkCLIShellReady})
	require.Contains(t, forkCLISystemText(ready.Prompt), "This chat is attached to a workspace, and bash runs in it.")
	require.Contains(t, forkCLISystemText(prompt), workspaceAttachedAwareness, "the source prompt is not changed")
	require.NotSame(t, compaction, got.Compaction)
	require.Equal(t, prompt, compaction.Options.Messages, "the compaction of the source env is not changed")
	require.Equal(t, len(prompt)+2, len(got.Prompt))

	bash := &forkCLIBashTool{}
	tooled := env
	tooled.Tools = []fantasy.AgentTool{bash}
	mac := forkCLIWithGuidance(tooled, &forkCLITurn{snap: snap, shell: forkCLIShellReady, agentOS: "darwin"})
	require.Len(t, mac.Tools, 1)
	require.NotSame(t, bash, mac.Tools[0])
	require.Contains(t, mac.Tools[0].Info().Description, "on this macOS agent, so run one `coder tool` command per bash call")
	require.NotContains(t, bash.Info().Description, "macOS", "the source tool is not changed")
	require.Contains(t, forkCLISystemText(mac.Prompt), "This workspace agent runs on macOS")
	for _, turn := range []*forkCLITurn{
		{snap: snap, shell: forkCLIShellReady, agentOS: "linux"},
		{snap: snap, shell: forkCLIShellReady},
		{snap: snap, shell: forkCLIShellStopped, agentOS: "darwin"},
	} {
		kept := forkCLIWithGuidance(tooled, turn)
		require.Same(t, bash, kept.Tools[0], "%q, shell %v", turn.agentOS, turn.shell)
		require.NotContains(t, forkCLISystemText(kept.Prompt), "This workspace agent runs on")
	}
}

// TestForkCLIPromptRewriteSources checks that the old text of each rewrite
// is still in its source, so an upstream change cannot leave flat tool text
// in a CLI prompt unnoticed, and rewrites a prompt that holds all of them.
func TestForkCLIPromptRewriteSources(t *testing.T) {
	t.Parallel()
	require.Contains(t, DefaultSystemPrompt, forkCLIFileToolsLine)

	worktree := "This chat works in its own git worktree at /w, on branch b." + subagentWorktreePaths
	user := fantasy.Message{Role: fantasy.MessageRoleUser, Content: []fantasy.MessagePart{fantasy.TextPart{Text: workspaceAttachedAwareness}}}
	prompt := []fantasy.Message{
		{Role: fantasy.MessageRoleSystem, Content: []fantasy.MessagePart{fantasy.TextPart{Text: DefaultSystemPrompt}}},
		{Role: fantasy.MessageRoleSystem, Content: []fantasy.MessagePart{&fantasy.TextPart{Text: workspaceAttachedAwareness}}},
		{Role: fantasy.MessageRoleSystem, Content: []fantasy.MessagePart{fantasy.TextPart{Text: worktree}}},
		user,
	}
	snap := &forkCLISnapshot{
		env:     turnEnvironment{BuiltinToolNames: map[string]bool{"execute": true}},
		catalog: forkCLICatalog{Entries: []forkCLICatalogEntry{{Name: "execute", Disposition: forkCLIShell, Source: forkCLISourceBuiltin}}},
		names:   map[string]int{"execute": 1},
	}
	require.True(t, snap.permitsShell())
	textOf := func(message fantasy.Message) string {
		t.Helper()
		require.Len(t, message.Content, 1)
		text, ok := fantasy.AsMessagePart[fantasy.TextPart](message.Content[0])
		require.True(t, ok)
		return text.Text
	}
	for _, tc := range []struct {
		shell    forkCLIShellState
		attached string
		worktree string
	}{
		{
			forkCLIShellReady, "This chat is attached to a workspace, and bash runs in it.",
			" bash starts in the worktree, and relative paths in coder tool file tools resolve to it.",
		},
		{
			forkCLIShellStopped, "This chat is attached to a workspace.",
			" Relative paths in coder tool file tools resolve to the worktree.",
		},
	} {
		got := forkCLIRewritePrompt(prompt, forkCLIRewrites(snap, tc.shell))
		require.Len(t, got, len(prompt))
		text := forkCLISystemText(got)
		for _, old := range []string{forkCLIFileToolsLine, workspaceAttachedAwareness, subagentWorktreePaths, "use execute for"} {
			require.NotContains(t, text, old, "shell %v", tc.shell)
		}
		require.Equal(t, strings.Replace(DefaultSystemPrompt, forkCLIFileToolsLine, "", 1), textOf(got[0]))
		require.Equal(t, tc.attached, textOf(got[1]))
		require.Equal(t, "This chat works in its own git worktree at /w, on branch b."+tc.worktree, textOf(got[2]))
		require.Equal(t, user, got[3], "a user message is not rewritten")
	}
	require.Equal(t, DefaultSystemPrompt, textOf(prompt[0]), "the source prompt is not changed")
}

func forkCLISystemText(messages []fantasy.Message) string {
	var b strings.Builder
	for _, message := range messages {
		if message.Role != fantasy.MessageRoleSystem {
			continue
		}
		for _, part := range message.Content {
			if text, ok := fantasy.AsMessagePart[fantasy.TextPart](part); ok {
				_, _ = b.WriteString(text.Text)
				_, _ = b.WriteString("\n")
			}
		}
	}
	return b.String()
}

// TestForkCLIE2EPromptPaths runs the path rules of the guidance on a real
// agent. The model's request carries the guidance. A file tool does not
// see the script's cd, so a relative path fails and an absolute one works,
// and `--json @file` reads the file from the script's directory.
func TestForkCLIE2EPromptPaths(t *testing.T) {
	t.Parallel()
	path, content := forkCLIE2ENote(t)
	dir := filepath.Dir(path)
	input, err := json.Marshal(map[string]string{"path": path})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "in.json"), input, 0o600))
	exe, err := os.Executable()
	require.NoError(t, err)

	shim := fmt.Sprintf(`coder() { shift; env %s=1 %s -test.run='^TestForkCLIE2EToolClient$' -- "$@"; }`,
		forkCLIE2EClientEnv, forkCLIE2EQuote(exe))
	command := shim + "; cd " + forkCLIE2EQuote(dir) + " || exit 9\n" +
		"coder tool read_file --path note.txt; echo rc=$?\n" +
		"coder tool read_file --path " + forkCLIE2EQuote(path) + "; echo rc=$?\n" +
		"coder tool read_file --json @in.json; echo rc=$?\n"
	f := newForkCLIE2E(t, forkCLIE2EOptions{steps: [][]chattest.AnthropicChunk{forkCLIBashStep(t, command)}})
	f.wait(t, database.ChatStatusWaiting)

	streams := f.streams()
	require.NotEmpty(t, streams)
	system := forkCLIRequestSystem(t, streams[0])
	require.Contains(t, system, "<bash-and-coder-tool>")
	require.Contains(t, system, "does not see a `cd`")

	output := f.bashResult(t).Output
	t.Log(output)
	parts := strings.Split(output, "rc=")
	require.Len(t, parts, 4, output)
	require.Contains(t, parts[0], "absolute")
	require.NotContains(t, parts[0], content)
	require.True(t, strings.HasPrefix(parts[1], "1\n"), output)
	require.Contains(t, parts[1], content)
	require.True(t, strings.HasPrefix(parts[2], "0\n"), output)
	require.Contains(t, parts[2], content)
	require.True(t, strings.HasPrefix(parts[3], "0"), output)
}

// forkCLIRequestSystem is the text of the system prompt of a request.
func forkCLIRequestSystem(t *testing.T, req chattest.AnthropicRequest) string {
	t.Helper()
	var system any
	require.NoError(t, json.Unmarshal(req.System, &system))
	var b strings.Builder
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			_, _ = b.WriteString(v)
			_, _ = b.WriteString("\n")
		case []any:
			for _, item := range v {
				walk(item)
			}
		case map[string]any:
			walk(v["text"])
		}
	}
	walk(system)
	return b.String()
}
