package forkclitool_test

import (
	"encoding/hex"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

func baseLaunch() forkclitool.Launch {
	return forkclitool.Launch{
		BindingID: uuid.MustParse("6a1f0c3e-6c7d-4b8e-9d1a-2f3b4c5d6e7f"),
		ChatID:    uuid.MustParse("0b9e8d7c-6b5a-4f3e-8d2c-1b0a9f8e7d6c"),
		ProcessID: "call_1",
		Request: forkclitool.ProcessRequest{
			Command:   "make test",
			WorkDir:   "/home/coder/project",
			Env:       map[string]string{"A": "1", "B": "2"},
			TimeoutMs: 1000,
		},
	}
}

// ProcessRequest must stay convertible to the request the agent runs, with
// the same JSON, so the digest covers what the agent starts.
func TestProcessRequestMatchesStartProcessRequest(t *testing.T) {
	t.Parallel()

	ours := reflect.TypeFor[forkclitool.ProcessRequest]()
	theirs := reflect.TypeFor[workspacesdk.StartProcessRequest]()
	require.True(t, ours.ConvertibleTo(theirs))
	require.Equal(t, theirs.NumField(), ours.NumField())
	for i := range ours.NumField() {
		require.Equal(t, theirs.Field(i).Name, ours.Field(i).Name)
		require.Equal(t, theirs.Field(i).Tag.Get("json"), ours.Field(i).Tag.Get("json"), ours.Field(i).Name)
	}
}

func TestLaunchDigest(t *testing.T) {
	t.Parallel()

	// A new execution field, here or upstream, must be added to the digest.
	require.Equal(t, 6, reflect.TypeFor[forkclitool.ProcessRequest]().NumField())
	require.Equal(t, 6, reflect.TypeFor[workspacesdk.StartProcessRequest]().NumField())

	base, err := forkclitool.LaunchDigest(baseLaunch())
	require.NoError(t, err)
	// The digest of a launch without a shell is the one from before the
	// shell field, so an agent and a server on either side agree.
	require.Equal(t, "21865b10eab6e22f73ce8246d090bb95806db6963651937d73011189bb6cf6ba", hex.EncodeToString(base[:]))
	again, err := forkclitool.LaunchDigest(baseLaunch())
	require.NoError(t, err)
	require.Equal(t, base, again)

	for name, mutate := range map[string]func(*forkclitool.Launch){
		"binding":    func(l *forkclitool.Launch) { l.BindingID = uuid.New() },
		"chat":       func(l *forkclitool.Launch) { l.ChatID = uuid.New() },
		"process":    func(l *forkclitool.Launch) { l.ProcessID = "call_2" },
		"command":    func(l *forkclitool.Launch) { l.Request.Command = "make lint" },
		"workdir":    func(l *forkclitool.Launch) { l.Request.WorkDir = "/tmp" },
		"env value":  func(l *forkclitool.Launch) { l.Request.Env["A"] = "2" },
		"env name":   func(l *forkclitool.Launch) { l.Request.Env = map[string]string{"A": "1", "C": "2"} },
		"env added":  func(l *forkclitool.Launch) { l.Request.Env["D"] = "" },
		"env none":   func(l *forkclitool.Launch) { l.Request.Env = nil },
		"background": func(l *forkclitool.Launch) { l.Request.Background = true },
		"timeout":    func(l *forkclitool.Launch) { l.Request.TimeoutMs = 2000 },
		"shell":      func(l *forkclitool.Launch) { l.Request.Shell = forkclitool.ShellBash },
		// Length prefixes keep field boundaries apart.
		"boundary": func(l *forkclitool.Launch) {
			l.Request.Command = "make test/home/coder"
			l.Request.WorkDir = "/project"
		},
		"env boundary": func(l *forkclitool.Launch) { l.Request.Env = map[string]string{"A": "1B", "": "2"} },
	} {
		l := baseLaunch()
		mutate(&l)
		got, err := forkclitool.LaunchDigest(l)
		require.NoError(t, err, name)
		require.NotEqual(t, base, got, name)
	}

	// Env order does not matter.
	reordered := baseLaunch()
	reordered.Request.Env = map[string]string{"B": "2", "A": "1"}
	got, err := forkclitool.LaunchDigest(reordered)
	require.NoError(t, err)
	require.Equal(t, base, got)

	for name, mutate := range map[string]func(*forkclitool.Launch){
		"no binding": func(l *forkclitool.Launch) { l.BindingID = uuid.Nil },
		"no chat":    func(l *forkclitool.Launch) { l.ChatID = uuid.Nil },
		"no process": func(l *forkclitool.Launch) { l.ProcessID = "" },
	} {
		l := baseLaunch()
		mutate(&l)
		_, err := forkclitool.LaunchDigest(l)
		require.Error(t, err, name)
	}
}
