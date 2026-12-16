package agentcontext_test

// This file is fork code for issue #600. It pushes resolved snapshots
// through coderd's ContextAPI to check that the schema keywords
// agent/x/agentmcp keeps never make coderd reject a push that the upstream
// split schemas pass.

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"golang.org/x/xerrors"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/agent/agentcontext"
	agentproto "github.com/coder/coder/v2/agent/proto"
	"github.com/coder/coder/v2/coderd/agentapi"
	"github.com/coder/coder/v2/coderd/database/dbmock"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

const (
	// These mirror the caps in coderd/agentapi/context.go.
	forkTestAggregateCap = 4 << 20
	forkTestBodyCap      = 256 << 10
	// forkTestPadBytes is the description size of each padding server.
	forkTestPadBytes = 200_000
)

var errForkStored = xerrors.New("store reached")

type forkSchemaClient struct {
	agentproto.DRPCAgentClient210
	api  *agentapi.ContextAPI
	sent *agentproto.PushContextStateRequest
}

func (c *forkSchemaClient) PushContextState(ctx context.Context, req *agentproto.PushContextStateRequest) (*agentproto.PushContextStateResponse, error) {
	c.sent = req
	return c.api.PushContextState(ctx, req)
}

type forkPushResult struct {
	err    error
	total  int
	wire   int
	bodies map[string]int
}

// forkPush pushes resources through a DRPCPusher to coderd's ContextAPI and
// measures the bodies coderd counted. The store fails every transaction
// with errForkStored, so that error means coderd accepted the push.
func forkPush(t *testing.T, resources []agentcontext.Resource) forkPushResult {
	t.Helper()
	dbm := dbmock.NewMockStore(gomock.NewController(t))
	dbm.EXPECT().InTx(gomock.Any(), gomock.Any()).Return(errForkStored).AnyTimes()
	client := &forkSchemaClient{api: &agentapi.ContextAPI{
		AgentID:  uuid.New(),
		Log:      slogtest.Make(t, &slogtest.Options{IgnoreErrors: true}),
		Clock:    quartz.NewMock(t),
		Database: dbm,
	}}
	ctx := testutil.Context(t, testutil.WaitLong)
	_, err := agentcontext.NewDRPCPusher(client).PushContextState(ctx, &agentcontext.PushRequest{
		Version:   1,
		Resources: resources,
		Initial:   true,
	})
	require.NotNil(t, client.sent)
	res := forkPushResult{err: err, wire: proto.Size(client.sent), bodies: map[string]int{}}
	for _, r := range client.sent.GetResources() {
		body, merr := protojson.MarshalOptions{UseProtoNames: true}.Marshal(agentproto.ForkContextBody(r))
		require.NoError(t, merr)
		res.bodies[r.GetSource()] = len(body)
		res.total += len(body)
	}
	return res
}

func requireForkAccepted(t *testing.T, res forkPushResult) {
	t.Helper()
	require.ErrorIs(t, res.err, errForkStored)
	require.LessOrEqual(t, res.total, forkTestAggregateCap)
	require.LessOrEqual(t, res.wire, forkTestAggregateCap)
}

func requireForkRejected(t *testing.T, res forkPushResult, msg string) {
	t.Helper()
	require.ErrorIs(t, res.err, agentcontext.ErrPushInvalid)
	require.ErrorContains(t, res.err, msg)
}

// forkRefTool returns a tool whose property points into $defs, as
// agent/x/agentmcp keeps it, and the split form that upstream pushes.
func forkRefTool(name string) (kept, split agentcontext.MCPTool) {
	split = agentcontext.MCPTool{
		Name:        name,
		Description: "Takes an item.",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"item": map[string]any{"$ref": "#/$defs/item"}},
			"required":   []any{"item"},
		},
	}
	kept = split
	kept.InputSchema = maps.Clone(split.InputSchema)
	kept.InputSchema["$schema"] = "https://json-schema.org/draft/2020-12/schema"
	kept.InputSchema["$defs"] = map[string]any{
		"item": map[string]any{"type": "string", "description": strings.Repeat("d", 2000)},
	}
	return kept, split
}

func forkPadTool(n int) agentcontext.MCPTool {
	return agentcontext.MCPTool{Name: "pad", Description: strings.Repeat("p", n)}
}

// forkFixture is a workspace with one instruction file, MCP servers whose
// tools carry $defs, and padding servers that fill the push.
type forkFixture struct {
	dir         string
	kept, split []agentcontext.MCPServerStatus
	pads        []agentcontext.MCPServerStatus
}

func newForkFixture(t *testing.T, servers map[string][]string) *forkFixture {
	t.Helper()
	f := &forkFixture{dir: t.TempDir()}
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, "AGENTS.md"), []byte(strings.Repeat("a", 60<<10)), 0o600))
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		kept := agentcontext.MCPServerStatus{Name: name, Connected: true}
		split := kept
		for _, tool := range servers[name] {
			k, s := forkRefTool(tool)
			kept.Tools = append(kept.Tools, k)
			split.Tools = append(split.Tools, s)
		}
		f.kept = append(f.kept, kept)
		f.split = append(f.split, split)
	}
	return f
}

func (f *forkFixture) resolve(servers []agentcontext.MCPServerStatus) []agentcontext.Resource {
	all := slices.Concat(servers, f.pads)
	r := &agentcontext.Resolver{MCPResources: func() []agentcontext.Resource {
		return agentcontext.ForkBuildMCPServerResources(all)
	}}
	return r.Resolve([]agentcontext.ScanRoot{{Path: f.dir}}).Resources
}

// padTo adds padding servers until the split push has exactly target
// aggregate body bytes.
func (f *forkFixture) padTo(t *testing.T, target int) {
	t.Helper()
	pad := func(i, n int) agentcontext.MCPServerStatus {
		return agentcontext.MCPServerStatus{
			Name:      fmt.Sprintf("pad-%02d", i),
			Connected: true,
			Tools:     []agentcontext.MCPTool{forkPadTool(n)},
		}
	}
	f.pads = []agentcontext.MCPServerStatus{pad(0, 1)}
	one := forkPush(t, f.resolve(f.split)).total
	f.pads = append(f.pads, pad(1, 1))
	perPad := forkPush(t, f.resolve(f.split)).total - one
	full := (target - one) / (perPad + forkTestPadBytes - 1)
	f.pads = f.pads[:0]
	for i := range full {
		f.pads = append(f.pads, pad(i, forkTestPadBytes))
	}
	last := target - one - full*(perPad+forkTestPadBytes-1) + 1
	f.pads = append(f.pads, pad(full, last))
	require.Equal(t, target, forkPush(t, f.resolve(f.split)).total)
}

// forms names the form of each tool of the servers with $defs.
func (f *forkFixture) forms(t *testing.T, resources []agentcontext.Resource) []string {
	t.Helper()
	var forms []string
	for i, server := range f.kept {
		got := forkFindServer(t, resources, server.Name)
		require.Equal(t, agentcontext.ForkHashMCPServer(got.Name, got.Tools), got.ContentHash)
		for j, tool := range got.Tools {
			split := f.split[i].Tools[j]
			marked := split
			marked.InputSchema = map[string]any{}
			maps.Copy(marked.InputSchema, split.InputSchema)
			marked.InputSchema[workspacesdk.ForkMCPSchemaIncompleteKey] = true
			switch {
			case forkSameTool(tool, server.Tools[j]):
				forms = append(forms, "kept")
			case forkSameTool(tool, marked):
				forms = append(forms, "marked")
			case forkSameTool(tool, split):
				forms = append(forms, "split")
			default:
				t.Fatalf("tool %s/%s has an unexpected schema: %v", server.Name, tool.Name, tool.InputSchema)
			}
		}
	}
	return forms
}

func forkSameTool(a, b agentcontext.MCPTool) bool {
	return agentcontext.ForkHashMCPServer("", []agentcontext.MCPTool{a}) == agentcontext.ForkHashMCPServer("", []agentcontext.MCPTool{b})
}

func forkFindServer(t *testing.T, resources []agentcontext.Resource, name string) agentcontext.Resource {
	t.Helper()
	for _, r := range resources {
		if r.Kind == agentcontext.KindMCPServer && r.Name == name {
			return r
		}
	}
	t.Fatalf("no MCP server resource %q", name)
	return agentcontext.Resource{}
}

// requireOthersUnchanged checks that every resource other than the servers
// with $defs is the one the split snapshot holds.
func (f *forkFixture) requireOthersUnchanged(t *testing.T, got, split []agentcontext.Resource) {
	t.Helper()
	require.Len(t, got, len(split))
	kinds := map[agentcontext.ResourceKind]bool{}
	for i := range split {
		require.Equal(t, split[i].ID, got[i].ID)
		kinds[got[i].Kind] = true
		if !slices.ContainsFunc(f.kept, func(s agentcontext.MCPServerStatus) bool { return s.Name == got[i].Name }) {
			require.Equal(t, split[i], got[i])
		}
	}
	require.True(t, kinds[agentcontext.KindInstructionFile], "the instruction file is part of the push")
}

// TestForkFitMCPSchemas checks the schema keywords against coderd's real
// push validation when other resources fill the push.
func TestForkFitMCPSchemas(t *testing.T) {
	t.Parallel()

	servers := map[string][]string{"refs-a": {"a1", "a2"}, "refs-b": {"b1", "b2"}}

	t.Run("NearLimit", func(t *testing.T) {
		t.Parallel()
		f := newForkFixture(t, servers)
		f.padTo(t, forkTestAggregateCap-3000)

		split := f.resolve(f.split)
		requireForkAccepted(t, forkPush(t, split))

		// The servers as agent/x/agentmcp builds them, without the fit,
		// push the previously valid snapshot over coderd's cap.
		unfitted := slices.Clone(split)
		for _, built := range agentcontext.ForkBuildMCPServerResources(f.kept) {
			i := slices.IndexFunc(unfitted, func(r agentcontext.Resource) bool { return r.ID == built.ID })
			unfitted[i] = built
		}
		requireForkRejected(t, forkPush(t, unfitted), "aggregate body size exceeds")

		fitted := f.resolve(f.kept)
		requireForkAccepted(t, forkPush(t, fitted))
		require.Equal(t, []string{"kept", "marked", "marked", "marked"}, f.forms(t, fitted))
		f.requireOthersUnchanged(t, fitted, split)
		require.Equal(t, fitted, f.resolve(f.kept), "the fit is deterministic")
	})

	t.Run("SufficientRoom", func(t *testing.T) {
		t.Parallel()
		f := newForkFixture(t, servers)

		fitted := f.resolve(f.kept)
		requireForkAccepted(t, forkPush(t, fitted))
		require.Equal(t, []string{"kept", "kept", "kept", "kept"}, f.forms(t, fitted))
		for _, built := range agentcontext.ForkBuildMCPServerResources(f.kept) {
			require.Equal(t, built, forkFindServer(t, fitted, built.Name))
		}
		f.requireOthersUnchanged(t, fitted, f.resolve(f.split))
	})

	t.Run("NoRoomForMarkers", func(t *testing.T) {
		t.Parallel()
		f := newForkFixture(t, servers)
		f.padTo(t, forkTestAggregateCap-20)

		// The tools fall back to the upstream split, which coderd
		// accepts as it does upstream.
		split := f.resolve(f.split)
		fitted := f.resolve(f.kept)
		require.Equal(t, split, fitted)
		requireForkAccepted(t, forkPush(t, fitted))
	})

	t.Run("AlreadyOversized", func(t *testing.T) {
		t.Parallel()
		f := newForkFixture(t, servers)
		f.padTo(t, forkTestAggregateCap+3000)

		// The push fails exactly as the upstream split push does, and
		// the fit drops nothing.
		split := f.resolve(f.split)
		requireForkRejected(t, forkPush(t, split), "aggregate body size exceeds")
		fitted := f.resolve(f.kept)
		require.Equal(t, split, fitted)
		requireForkRejected(t, forkPush(t, fitted), "aggregate body size exceeds")
	})

	t.Run("BodyNearCap", func(t *testing.T) {
		t.Parallel()
		f := newForkFixture(t, map[string][]string{"refs-a": {"a1", "a2"}})
		f.kept[0].Tools = append(f.kept[0].Tools, forkPadTool(1))
		f.split[0].Tools = append(f.split[0].Tools, forkPadTool(1))
		body := forkPush(t, f.resolve(f.split)).bodies["refs-a"]
		n := forkTestBodyCap - 3000 - body + 1
		f.kept[0].Tools[2], f.split[0].Tools[2] = forkPadTool(n), forkPadTool(n)

		split := f.resolve(f.split)
		res := forkPush(t, split)
		requireForkAccepted(t, res)
		require.Equal(t, forkTestBodyCap-3000, res.bodies["refs-a"])
		requireForkRejected(t, forkPush(t, agentcontext.ForkBuildMCPServerResources(f.kept)), "byte cap")

		fitted := f.resolve(f.kept)
		requireForkAccepted(t, forkPush(t, fitted))
		got := f.forms(t, fitted)
		require.Equal(t, []string{"kept", "marked", "kept"}, got)
	})
}
