package agentproc

// This file is fork code: it writes all output of a job that a chat started
// to a log file with caps, for the Bash executor of #723. Upstream does not
// have it.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/spf13/afero"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/agent/agentchat"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

const (
	// forkJobLogReadDefault and forkJobLogReadMax bound one read of a log.
	forkJobLogReadDefault = 64 << 10
	forkJobLogReadMax     = 1 << 20
)

var errForkJobLogRemoved = xerrors.New("the log was removed")

// forkJobLogLimits are the caps of job logs.
type forkJobLogLimits struct {
	// jobBytes and jobLines cap one log.
	jobBytes int64
	jobLines int64
	// chatBytes caps the logs of one chat together, and agentBytes the
	// logs of all chats.
	chatBytes  int64
	agentBytes int64
	// minFree is the free space of the log's disk below which a log takes
	// no more output. A log checks it when it is created and each time it
	// took checkEvery more bytes.
	minFree    uint64
	checkEvery int64
}

func forkDefaultJobLogLimits() forkJobLogLimits {
	return forkJobLogLimits{
		jobBytes:   50 << 20,
		jobLines:   1_000_000,
		chatBytes:  200 << 20,
		agentBytes: 1 << 30,
		minFree:    1 << 30,
		checkEvery: 8 << 20,
	}
}

// forkJobLogQuota counts the bytes the job logs hold, per chat and for the
// agent.
type forkJobLogQuota struct {
	mu    sync.Mutex
	agent int64
	chats map[uuid.UUID]int64
}

// reserve takes up to n bytes of the quota of chat chatID and of the agent.
// It returns how many it took and, when that is fewer than n, the reason.
func (q *forkJobLogQuota) reserve(lim forkJobLogLimits, chatID uuid.UUID, n int64) (int64, string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	got, cut := n, ""
	if left := max(lim.chatBytes-q.chats[chatID], 0); got > left {
		got, cut = left, workspacesdk.ForkJobLogCutChatQuota
	}
	if left := max(lim.agentBytes-q.agent, 0); got > left {
		got, cut = left, workspacesdk.ForkJobLogCutAgentQuota
	}
	if got > 0 {
		if q.chats == nil {
			q.chats = make(map[uuid.UUID]int64)
		}
		q.chats[chatID] += got
		q.agent += got
	}
	return got, cut
}

// release gives n bytes back to the quota of chat chatID and of the agent.
func (q *forkJobLogQuota) release(chatID uuid.UUID, n int64) {
	if n <= 0 {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.agent -= n
	if left := q.chats[chatID] - n; left > 0 {
		q.chats[chatID] = left
	} else {
		delete(q.chats, chatID)
	}
}

// forkJobLog is the log of a job. A failed write cuts the log and leaves
// the job and its process output as they are.
type forkJobLog struct {
	logger    slog.Logger
	fs        afero.Fs
	lim       forkJobLogLimits
	freeBytes func(path string) (uint64, error)
	quota     *forkJobLogQuota
	chatID    uuid.UUID

	mu sync.Mutex
	// path is "" when no file was created.
	path string
	// file is nil once the log takes no more output.
	file  afero.File
	bytes int64
	lines int64
	// unchecked counts the bytes taken since free space was checked.
	unchecked int64
	cut       string
	removed   bool
}

// forkChatJobLogDir returns the directory of the job logs of chat chatID in
// the home directory home, next to the chat's scratch directory.
func forkChatJobLogDir(home string, chatID uuid.UUID) string {
	return filepath.Join(filepath.Dir(ForkChatScratchDir(home, chatID)), "jobs")
}

// forkNewJobLog creates the log of job id of chat chatID, or returns nil
// for a job that no chat started. A log that cannot be created, or whose
// disk has too little free space, is returned cut, so the job runs without
// it.
func (m *manager) forkNewJobLog(chatID uuid.UUID, id string) *forkJobLog {
	if chatID == uuid.Nil {
		return nil
	}
	lim := forkDefaultJobLogLimits()
	if m.fork.logLimits != nil {
		lim = *m.fork.logLimits
	}
	freeBytes := m.fork.freeBytes
	if freeBytes == nil {
		freeBytes = forkFreeBytes
	}
	l := &forkJobLog{
		logger:    m.logger.With(slog.F("chat_id", chatID.String()), slog.F("id", id)),
		fs:        m.fs,
		lim:       lim,
		freeBytes: freeBytes,
		quota:     &m.fork.logQuota,
		chatID:    chatID,
	}
	// The ID names the file, so it must be a UUID.
	if _, err := uuid.Parse(id); err != nil {
		l.fail("job log name", err)
		return l
	}
	dir, err := m.forkEnsureChatDir(chatID, forkChatJobLogDir)
	if err != nil {
		l.fail("create job log directory", err)
		return l
	}
	if l.lowDisk(dir) {
		l.cut = workspacesdk.ForkJobLogCutLowDisk
		return l
	}
	path := filepath.Join(dir, id+".log")
	f, err := m.fs.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		l.fail("create job log", err)
		return l
	}
	l.path, l.file = path, f
	return l
}

// fail cuts l after an error. The caller holds l.mu or owns l alone.
func (l *forkJobLog) fail(msg string, err error) {
	l.logger.Warn(context.Background(), msg, slog.F("path", l.path), slog.Error(err))
	l.cut = workspacesdk.ForkJobLogCutWriteFailed
	l.closeFile()
}

// lowDisk reports whether the disk of dir has less free space than a log
// needs. A failed check counts as enough space; a full disk still fails
// the write.
func (l *forkJobLog) lowDisk(dir string) bool {
	free, err := l.freeBytes(dir)
	return err == nil && free < l.lim.minFree
}

// write copies what fits under the caps of p to the log. The first byte
// that does not fit cuts the log.
func (l *forkJobLog) write(p []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return
	}
	n, cut := int64(len(p)), ""
	if left := l.lim.jobBytes - l.bytes; n > left {
		n, cut = left, workspacesdk.ForkJobLogCutJobBytes
	}
	if end, ok := forkLinesEnd(p[:n], l.lim.jobLines-l.lines); ok && end < n {
		n, cut = end, workspacesdk.ForkJobLogCutJobLines
	}
	if l.unchecked+n >= l.lim.checkEvery {
		l.unchecked = 0
		if l.lowDisk(filepath.Dir(l.path)) {
			n, cut = 0, workspacesdk.ForkJobLogCutLowDisk
		}
	}
	if got, quotaCut := l.quota.reserve(l.lim, l.chatID, n); got < n {
		n, cut = got, quotaCut
	}
	var err error
	written := 0
	if n > 0 {
		written, err = l.file.Write(p[:n])
	}
	l.quota.release(l.chatID, n-int64(written))
	l.bytes += int64(written)
	l.lines += int64(bytes.Count(p[:written], []byte{'\n'}))
	l.unchecked += int64(written)
	switch {
	case err != nil:
		l.fail("write job log", err)
	case cut != "":
		l.cut = cut
		l.closeFile()
	}
}

// forkLinesEnd returns the offset after newline k of p, and false when p
// has fewer than k newlines. For k 0 it returns 0.
func forkLinesEnd(p []byte, k int64) (int64, bool) {
	end := int64(0)
	for ; k > 0; k-- {
		i := bytes.IndexByte(p[end:], '\n')
		if i < 0 {
			return 0, false
		}
		end += int64(i) + 1
	}
	return end, true
}

// finish closes the file of l once the job wrote all its output. The file
// stays for reads. A nil l does nothing.
func (l *forkJobLog) finish() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closeFile()
}

// remove closes and removes the file of l and gives its bytes back to the
// quota. A nil l does nothing.
func (l *forkJobLog) remove() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.removed {
		return
	}
	l.removed = true
	l.closeFile()
	if l.path != "" {
		if err := l.fs.Remove(l.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			l.logger.Warn(context.Background(), "failed to remove job log", slog.F("path", l.path), slog.Error(err))
		}
	}
	l.quota.release(l.chatID, l.bytes)
}

// closeFile closes the file of l. The caller holds l.mu.
func (l *forkJobLog) closeFile() {
	if l.file == nil {
		return
	}
	if err := l.file.Close(); err != nil {
		l.logger.Warn(context.Background(), "failed to close job log", slog.F("path", l.path), slog.Error(err))
	}
	l.file = nil
}

// status returns what l holds, or nil for a nil l.
func (l *forkJobLog) status() *workspacesdk.ForkJobLog {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return &workspacesdk.ForkJobLog{Path: l.path, Bytes: l.bytes, Lines: l.lines, Cut: l.cut}
}

// read returns at most limit bytes of l from offset.
func (l *forkJobLog) read(offset, limit int64) (workspacesdk.ForkReadJobLogResponse, error) {
	l.mu.Lock()
	path, size, cut, removed, growing := l.path, l.bytes, l.cut, l.removed, l.file != nil
	l.mu.Unlock()
	if removed {
		return workspacesdk.ForkReadJobLogResponse{}, errForkJobLogRemoved
	}
	resp := workspacesdk.ForkReadJobLogResponse{Offset: offset, NextOffset: offset, Size: size, Growing: growing, Cut: cut}
	if offset >= size {
		return resp, nil
	}
	f, err := l.fs.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return workspacesdk.ForkReadJobLogResponse{}, errForkJobLogRemoved
	}
	if err != nil {
		return workspacesdk.ForkReadJobLogResponse{}, xerrors.Errorf("open job log: %w", err)
	}
	defer f.Close()
	buf := make([]byte, min(limit, size-offset))
	n, err := f.ReadAt(buf, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return workspacesdk.ForkReadJobLogResponse{}, xerrors.Errorf("read job log: %w", err)
	}
	resp.Data = string(buf[:n])
	resp.NextOffset = offset + int64(n)
	return resp, nil
}

// forkLogTee writes to the process output and to the log of the job.
type forkLogTee struct {
	out io.Writer
	log *forkJobLog
}

func (t *forkLogTee) Write(p []byte) (int, error) {
	t.log.write(p)
	return t.out.Write(p)
}

// attachLog sends the output of the job to its log as well. A tracked job
// tees what its reader copies; an untracked one tees the output of cmd.
func (j *forkJob) attachLog(cmd *exec.Cmd) {
	if j.log == nil {
		return
	}
	if j.tracked {
		j.out = &forkLogTee{out: j.out, log: j.log}
		return
	}
	tee := &forkLogTee{out: cmd.Stdout, log: j.log}
	cmd.Stdout, cmd.Stderr = tee, tee
}

// forkRemoveLogs removes the logs of procs once they are done.
func forkRemoveLogs(procs []*process) {
	for _, p := range procs {
		p.forkForget()
	}
}

// forkHandleJobLog answers a read of a job log with the offset and limit
// query parameters.
func (api *API) forkHandleJobLog(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "id")
	chat, _ := agentchat.FromContext(ctx)
	proc, ok := api.manager.get(chat.ID, id)
	if !ok {
		httpapi.Write(ctx, rw, http.StatusNotFound, codersdk.Response{
			Message: fmt.Sprintf("Process %q not found.", id),
		})
		return
	}
	if proc.fork == nil || proc.fork.log == nil {
		httpapi.Write(ctx, rw, http.StatusNotFound, codersdk.Response{
			Message: fmt.Sprintf("Process %q has no log.", id),
		})
		return
	}
	offset, limit, err := forkJobLogRange(r.URL.Query())
	if err != nil {
		httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
			Message: "Invalid log range.",
			Detail:  err.Error(),
		})
		return
	}
	resp, err := proc.fork.log.read(offset, limit)
	if errors.Is(err, errForkJobLogRemoved) {
		httpapi.Write(ctx, rw, http.StatusNotFound, codersdk.Response{
			Message: fmt.Sprintf("Process %q has no log.", id),
		})
		return
	}
	if err != nil {
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Failed to read the log.",
			Detail:  err.Error(),
		})
		return
	}
	httpapi.Write(ctx, rw, http.StatusOK, resp)
}

// forkJobLogRange parses the offset and limit of a log read. A limit above
// forkJobLogReadMax reads forkJobLogReadMax.
func forkJobLogRange(q url.Values) (offset, limit int64, err error) {
	limit = forkJobLogReadDefault
	if s := q.Get("offset"); s != "" {
		offset, err = strconv.ParseInt(s, 10, 64)
		if err != nil || offset < 0 {
			return 0, 0, xerrors.Errorf("offset must be a number of at least 0, got %q", s)
		}
	}
	if s := q.Get("limit"); s != "" {
		limit, err = strconv.ParseInt(s, 10, 64)
		if err != nil || limit < 1 {
			return 0, 0, xerrors.Errorf("limit must be a number of at least 1, got %q", s)
		}
	}
	return offset, min(limit, forkJobLogReadMax), nil
}
