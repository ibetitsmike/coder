package forktoolbridge_test

import (
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/agent/x/forktoolbridge"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

func baseLaunch() forktoolbridge.Launch {
	return forktoolbridge.Launch{
		BindingID: uuid.MustParse("6a1f0c3e-6c7d-4b8e-9d1a-2f3b4c5d6e7f"),
		ChatID:    uuid.MustParse("0b9e8d7c-6b5a-4f3e-8d2c-1b0a9f8e7d6c"),
		ProcessID: "call_1",
		Request: workspacesdk.StartProcessRequest{
			Command:   "make test",
			WorkDir:   "/home/coder/project",
			Env:       map[string]string{"A": "1", "B": "2"},
			TimeoutMs: 1000,
		},
	}
}

func TestLaunchDigest(t *testing.T) {
	t.Parallel()

	// A new execution field must be added to the digest.
	require.Equal(t, 5, reflect.TypeFor[workspacesdk.StartProcessRequest]().NumField())

	base, err := forktoolbridge.LaunchDigest(baseLaunch())
	require.NoError(t, err)
	again, err := forktoolbridge.LaunchDigest(baseLaunch())
	require.NoError(t, err)
	require.Equal(t, base, again)

	for name, mutate := range map[string]func(*forktoolbridge.Launch){
		"binding":    func(l *forktoolbridge.Launch) { l.BindingID = uuid.New() },
		"chat":       func(l *forktoolbridge.Launch) { l.ChatID = uuid.New() },
		"process":    func(l *forktoolbridge.Launch) { l.ProcessID = "call_2" },
		"command":    func(l *forktoolbridge.Launch) { l.Request.Command = "make lint" },
		"workdir":    func(l *forktoolbridge.Launch) { l.Request.WorkDir = "/tmp" },
		"env value":  func(l *forktoolbridge.Launch) { l.Request.Env["A"] = "2" },
		"env name":   func(l *forktoolbridge.Launch) { l.Request.Env = map[string]string{"A": "1", "C": "2"} },
		"env added":  func(l *forktoolbridge.Launch) { l.Request.Env["D"] = "" },
		"env none":   func(l *forktoolbridge.Launch) { l.Request.Env = nil },
		"background": func(l *forktoolbridge.Launch) { l.Request.Background = true },
		"timeout":    func(l *forktoolbridge.Launch) { l.Request.TimeoutMs = 2000 },
		// Length prefixes keep field boundaries apart.
		"boundary": func(l *forktoolbridge.Launch) {
			l.Request.Command = "make test/home/coder"
			l.Request.WorkDir = "/project"
		},
		"env boundary": func(l *forktoolbridge.Launch) { l.Request.Env = map[string]string{"A": "1B", "": "2"} },
	} {
		l := baseLaunch()
		mutate(&l)
		got, err := forktoolbridge.LaunchDigest(l)
		require.NoError(t, err, name)
		require.NotEqual(t, base, got, name)
	}

	// Env order does not matter.
	reordered := baseLaunch()
	reordered.Request.Env = map[string]string{"B": "2", "A": "1"}
	got, err := forktoolbridge.LaunchDigest(reordered)
	require.NoError(t, err)
	require.Equal(t, base, got)

	for name, mutate := range map[string]func(*forktoolbridge.Launch){
		"no binding": func(l *forktoolbridge.Launch) { l.BindingID = uuid.Nil },
		"no chat":    func(l *forktoolbridge.Launch) { l.ChatID = uuid.Nil },
		"no process": func(l *forktoolbridge.Launch) { l.ProcessID = "" },
	} {
		l := baseLaunch()
		mutate(&l)
		_, err := forktoolbridge.LaunchDigest(l)
		require.Error(t, err, name)
	}
}
