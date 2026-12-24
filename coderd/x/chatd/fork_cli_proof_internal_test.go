package chatd

import (
	"context"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

// TestForkCLIProofNoHostExecution sends every command shape through bash
// in every shell state the park fixture can bind: a literal read, a
// script, a pipe, an async read, discovery, a bootstrap call and a client
// control action. Without a ready shell nothing starts a process: the
// shapes that need a shell get the shell state's refusal, and the rest
// run on the server or park for the client. The ready state starts the
// three shell shapes, which shows the recorder sees a start. Each shape
// is counted, as admitted by the turn's policy or refused for the shell,
// so a shape that never reaches its path fails the test. No file of the
// package outside tests imports os/exec, so the server host runs no
// command for bash.
func TestForkCLIProofNoHostExecution(t *testing.T) {
	t.Parallel()
	const (
		script    = "ls"
		pipe      = "coder tool list | grep read"
		discovery = "coder tool list"
	)
	async := `{"command":"` + forkCLILiteralRead + `","description":"d","async_after_ms":10000}`
	onServer := []string{forkCLILiteralRead, discovery, forkCLIControlCommand, forkCLIEnterCommand}
	inShell := []string{script, pipe, forkCLILiteralRead}
	for _, tc := range []struct {
		name    string
		state   forkCLIShellState
		bind    bool
		ready   bool
		stopped bool
	}{
		{name: "Detached", state: forkCLIShellDetached},
		{name: "Building", state: forkCLIShellBuilding, bind: true},
		{name: "Stopped", state: forkCLIShellStopped, bind: true, stopped: true},
		{name: "Ready", state: forkCLIShellReady, bind: true, ready: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parity := &forkCLIParityConn{}
			var conn workspacesdk.AgentConn
			if tc.bind {
				conn = forkCLIScriptParityConn{parity}
			}
			var mu sync.Mutex
			admitted := make(map[string]bool)
			var dials atomic.Int32
			f := newForkCLIParkFixture(t, forkCLIParkOptions{
				conn:    conn,
				ready:   tc.ready,
				stopped: tc.stopped,
				script:  true,
				control: forkCLIControlScope(),
				admit: func(input forkCLIShellInput) error {
					mu.Lock()
					defer mu.Unlock()
					admitted[input.Command] = true
					return nil
				},
				setup: func(server *Server, _ database.Store, _ database.User, _ database.Organization) {
					server.agentConnFn = func(context.Context, uuid.UUID) (workspacesdk.AgentConn, func(), error) {
						dials.Add(1)
						return nil, nil, xerrors.New("no agent")
					}
				},
				steps: [][]chattest.AnthropicChunk{
					forkCLIBashStep(t, forkCLILiteralRead),
					forkCLIBashStep(t, script),
					forkCLIBashStep(t, pipe),
					chattest.AnthropicToolCallChunks(forkCLIBashToolName, async),
					forkCLIBashStep(t, discovery),
					forkCLIBashStep(t, forkCLIControlCommand),
					forkCLIBashStep(t, forkCLIEnterCommand),
				},
			})
			f.wait(t, database.ChatStatusRequiresAction)

			results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
			require.Len(t, results, 6)
			refusal := forkCLINoShellError(tc.state).Error()
			refused := 0
			for _, result := range results {
				if strings.Contains(string(result.Result), refusal) {
					refused++
				}
			}
			mu.Lock()
			got := slices.Sorted(maps.Keys(admitted))
			mu.Unlock()
			var starts []string
			for _, call := range parity.recorded() {
				if strings.HasPrefix(call, "start ") {
					starts = append(starts, strings.TrimPrefix(call, "start "))
				}
			}
			if tc.ready {
				require.Zero(t, refused)
				require.ElementsMatch(t, append(slices.Clone(onServer), script, pipe), got)
				require.ElementsMatch(t, inShell, starts)
				return
			}
			require.Equal(t, 3, refused, "the script, the pipe and the async read")
			require.ElementsMatch(t, onServer, got)
			require.Empty(t, starts)
			require.Contains(t, string(results[4].Result), forkCLIReadFileTool)
			require.Contains(t, string(results[5].Result), "No templates are available to this chat")
			require.Len(t, f.sdk.recorded(), 0)
			if !tc.bind {
				require.Zero(t, dials.Load())
			}
		})
	}

	t.Run("NoExecImport", func(t *testing.T) {
		t.Parallel()
		fset := token.NewFileSet()
		err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			for _, spec := range file.Imports {
				if name, _ := strconv.Unquote(spec.Path.Value); name == "os/exec" {
					return xerrors.Errorf("%s imports os/exec", path)
				}
			}
			return nil
		})
		require.NoError(t, err)
	})
}

// TestForkCLIProofNoFabricatedClientResult parks a client control action
// that the model sent through bash, and the client never answers. The
// server writes no result for the call and never runs the client tool: a
// parked call stays pending with its row and marker, an archived chat
// keeps it pending, and an interrupt ends it with the interrupt error and
// the next model turn sees only that error.
func TestForkCLIProofNoFabricatedClientResult(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, f *forkCLIParkFixture)
	}{
		{name: "Pending"},
		{name: "Archived", end: func(t *testing.T, f *forkCLIParkFixture) {
			f.store.force(t, f.chat.ID, func(params *database.UpdateChatExecutionStateParams) { params.Archived = true })
		}},
		{name: "Interrupted", end: func(t *testing.T, f *forkCLIParkFixture) {
			chat, err := f.store.db.GetChatByID(f.ctx, f.chat.ID)
			require.NoError(t, err)
			_, _, err = f.server.InterruptChat(f.ctx, chat)
			require.NoError(t, err)
			f.wait(t, database.ChatStatusWaiting)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newForkCLIParkFixture(t, forkCLIParkOptions{
				authz: true,
				steps: [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIEnterCommand)},
			})
			f.wait(t, database.ChatStatusRequiresAction)
			if tc.end != nil {
				tc.end(t, f)
			}
			require.Empty(t, f.sdk.recorded())
			results := f.store.results(t, f.chat.ID)
			if tc.name != "Interrupted" {
				require.Len(t, f.streams(), 1)
				require.Empty(t, results)
				require.Equal(t, 1, f.store.rows(t, f.chat.ID))
				require.Equal(t, 1, f.store.markers(t, f.chat.ID))
				return
			}
			require.Len(t, results, 1)
			require.True(t, results[0].IsError)
			require.JSONEq(t, `"Tool execution interrupted by user"`, string(results[0].Result))
			require.Zero(t, f.store.rows(t, f.chat.ID))
			require.Zero(t, f.store.markers(t, f.chat.ID))
			// The interrupt returns the chat to running with the
			// synthesized error, so the model sees that and nothing else.
			streams := f.streams()
			require.Len(t, streams, 2)
			last := streams[1].Messages[len(streams[1].Messages)-1]
			require.Contains(t, string(last.Content), "Tool execution interrupted by user")
			require.Contains(t, string(last.Content), `"is_error":true`)
		})
	}
}
