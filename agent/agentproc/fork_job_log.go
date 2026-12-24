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
	"strings"
	"sync"
	"time"
	"unicode/utf8"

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
	// forkJobLogLeftoverAge is the age, by modification time, past which the
	// first job log of an agent run removes the job logs it finds in the
	// home directory. They are left over from an earlier run. Another agent
	// that shares the home directory keeps a log only while its job runs
	// and for an hour after, so it loses one only for a job that wrote
	// nothing for this long.
	forkJobLogLeftoverAge = 7 * 24 * time.Hour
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
// agent. When a log needs bytes that its chat or the agent has no more of,
// the logs of exited jobs give theirs up, oldest first.
type forkJobLogQuota struct {
	mu    sync.Mutex
	agent int64
	chats map[uuid.UUID]int64
	// exited holds the logs of exited jobs in the order they exited. A job
	// exits when its process group ended, also when a process that left
	// the group with setsid still writes its output. A job whose group
	// still runs keeps its log.
	exited []*forkJobLog
}

// reserve takes up to n bytes for l of the quota of its chat and of the
// agent. When the quota of the chat falls short, it evicts the logs of the
// chat's exited jobs, oldest first; when the quota of the agent falls
// short of what the chat allows, those of any chat. It cuts only when no
// such log is left. It returns how many bytes it took and, when that is
// fewer than n, the reason.
//
// It removes the files of the evicted logs after it let go of q.mu, and it
// takes no lock of a log while it holds q.mu, so a writer that holds the
// write lock of its own log can evict others.
func (q *forkJobLogQuota) reserve(lim forkJobLogLimits, l *forkJobLog, n int64) (int64, string) {
	q.mu.Lock()
	var evicted []*forkJobLog
	defer func() {
		q.mu.Unlock()
		for _, v := range evicted {
			v.evict()
		}
	}()
	if l.gone {
		return 0, workspacesdk.ForkJobLogCutEvicted
	}
	for {
		var victim *forkJobLog
		if q.chats[l.chatID]+n > lim.chatBytes {
			victim = q.oldestExitedLocked(l, l.chatID)
		}
		if want := min(n, max(lim.chatBytes-q.chats[l.chatID], 0)); victim == nil && q.agent+want > lim.agentBytes {
			victim = q.oldestExitedLocked(l, uuid.Nil)
		}
		if victim == nil {
			break
		}
		q.dropLocked(victim)
		evicted = append(evicted, victim)
	}
	got, cut := n, ""
	if left := max(lim.chatBytes-q.chats[l.chatID], 0); got > left {
		got, cut = left, workspacesdk.ForkJobLogCutChatQuota
	}
	if left := max(lim.agentBytes-q.agent, 0); got > left {
		got, cut = left, workspacesdk.ForkJobLogCutAgentQuota
	}
	if got > 0 {
		if q.chats == nil {
			q.chats = make(map[uuid.UUID]int64)
		}
		q.chats[l.chatID] += got
		q.agent += got
		l.held += got
	}
	return got, cut
}

// oldestExitedLocked returns the oldest exited log other than l that holds
// bytes, of chat chatID unless it is uuid.Nil, or nil. The caller holds
// q.mu.
func (q *forkJobLogQuota) oldestExitedLocked(l *forkJobLog, chatID uuid.UUID) *forkJobLog {
	for _, v := range q.exited {
		if v != l && v.held > 0 && (chatID == uuid.Nil || v.chatID == chatID) {
			return v
		}
	}
	return nil
}

// release gives back n of the bytes l holds.
func (q *forkJobLogQuota) release(l *forkJobLog, n int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.releaseLocked(l, n)
}

func (q *forkJobLogQuota) releaseLocked(l *forkJobLog, n int64) {
	n = min(n, l.held)
	if n <= 0 {
		return
	}
	l.held -= n
	q.agent -= n
	if left := q.chats[l.chatID] - n; left > 0 {
		q.chats[l.chatID] = left
	} else {
		delete(q.chats, l.chatID)
	}
}

// exited records that the job of l exited, so its log may be evicted.
func (q *forkJobLogQuota) exitedLog(l *forkJobLog) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !l.gone {
		q.exited = append(q.exited, l)
	}
}

// drop gives back all bytes l holds and takes no more for it.
func (q *forkJobLogQuota) drop(l *forkJobLog) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.dropLocked(l)
}

func (q *forkJobLogQuota) dropLocked(l *forkJobLog) {
	q.releaseLocked(l, l.held)
	l.gone = true
	for i, v := range q.exited {
		if v == l {
			q.exited = append(q.exited[:i], q.exited[i+1:]...)
			break
		}
	}
}

// forkJobLog is the log of a job. A failed write cuts the log and leaves
// the job and its process output as they are.
//
// The locks come in this order: wmu, then mu, then the quota's. reserve
// runs under wmu alone.
type forkJobLog struct {
	logger    slog.Logger
	fs        afero.Fs
	lim       forkJobLogLimits
	freeBytes func(path string) (uint64, error)
	quota     *forkJobLogQuota
	chatID    uuid.UUID

	// wmu makes writes one at a time.
	wmu sync.Mutex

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
	// removed is set once the file is gone: the manager forgot the job, or
	// the quota evicted its log.
	removed bool

	// held and gone are guarded by the quota's lock. held counts the bytes
	// of the quota l holds. gone is set once l takes no more of it.
	held int64
	gone bool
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
	m.fork.sweepOnce.Do(m.forkSweepJobLogs)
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
	l.wmu.Lock()
	defer l.wmu.Unlock()
	n, cut, ok := l.fit(p)
	if !ok {
		return
	}
	if n > 0 {
		if got, quotaCut := l.quota.reserve(l.lim, l, n); got < n {
			n, cut = got, quotaCut
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		// The quota evicted the log meanwhile.
		l.quota.release(l, n)
		return
	}
	var err error
	written := 0
	if n > 0 {
		written, err = l.file.Write(p[:n])
	}
	l.quota.release(l, n-int64(written))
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

// fit returns how many bytes of p fit under the caps of the job and the
// free space of the disk, the reason when that is fewer than all, and
// false when the log takes no more output. The caller holds l.wmu.
func (l *forkJobLog) fit(p []byte) (int64, string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return 0, "", false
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
	return n, cut, true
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

// exited records that the job of l exited, so the quota may evict its log.
// A nil l does nothing.
func (l *forkJobLog) exited() {
	if l == nil {
		return
	}
	l.quota.exitedLog(l)
}

// remove closes and removes the file of l and gives its bytes back to the
// quota. A nil l does nothing.
func (l *forkJobLog) remove() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.removeFile()
	l.quota.drop(l)
}

// evict removes the file of l after the quota dropped it.
func (l *forkJobLog) evict() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.removed {
		return
	}
	l.cut = workspacesdk.ForkJobLogCutEvicted
	l.removeFile()
}

// removeFile closes and removes the file of l once. The caller holds l.mu,
// as a read does while its file is open, so the removal never meets an
// open handle of the agent, which Windows refuses. When another program
// holds the file, the removal fails with a warning and the leftover sweep
// of a later agent run removes the file.
func (l *forkJobLog) removeFile() {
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
	path := l.path
	if l.cut == workspacesdk.ForkJobLogCutEvicted {
		path = ""
	}
	return &workspacesdk.ForkJobLog{Path: path, Bytes: l.bytes, Lines: l.lines, Cut: l.cut}
}

// read returns at most limit bytes of l from offset, and at most
// forkJobLogReadMax. It opens and reads the file under l.mu, so a removal
// waits for it.
func (l *forkJobLog) read(offset, limit int64) (workspacesdk.ForkReadJobLogResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	limit = min(limit, forkJobLogReadMax)
	path, size, cut, growing := l.path, l.bytes, l.cut, l.file != nil
	if l.removed {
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
	// Read up to a character's worth past limit, so the range can end
	// after the character that starts at its last byte.
	buf := make([]byte, min(limit+utf8.UTFMax-1, size-offset))
	n, err := f.ReadAt(buf, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return workspacesdk.ForkReadJobLogResponse{}, xerrors.Errorf("read job log: %w", err)
	}
	buf = buf[:n]
	end := min(int(limit), n)
	if end < n || growing {
		end = forkRangeEnd(buf, end, growing)
	}
	resp.Data = string(buf[:end])
	resp.NextOffset = offset + int64(end)
	return resp, nil
}

// forkRangeEnd moves end, the end of a range of buf, so the range does not
// split a character when more of the log follows. A character that starts
// in the range and ends in buf extends it; one that starts at the range's
// first byte and does not end in buf ends the range at its start when the
// log grows, so the range is empty until the rest arrives. Invalid bytes,
// also a prefix that the bytes of buf already make invalid, keep end, so a
// read makes progress.
func forkRangeEnd(buf []byte, end int, growing bool) int {
	if end == 0 {
		return 0
	}
	i := end - 1
	for i > 0 && i > end-utf8.UTFMax && !utf8.RuneStart(buf[i]) {
		i--
	}
	if !utf8.RuneStart(buf[i]) {
		return end
	}
	need := i + forkRuneLen(buf[i])
	switch {
	case need <= end:
		return end
	case i > 0:
		return i
	case need <= len(buf):
		if utf8.Valid(buf[:need]) {
			return need
		}
		return end
	case growing && !utf8.FullRune(buf):
		return 0
	default:
		return end
	}
}

// forkRuneLen returns the length of the character that byte b starts, by
// its leading bits, or 1 for a byte no character starts with.
func forkRuneLen(b byte) int {
	switch {
	case b&0xF8 == 0xF0:
		return 4
	case b&0xF0 == 0xE0:
		return 3
	case b&0xE0 == 0xC0:
		return 2
	default:
		return 1
	}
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

// forkReapAt returns when the reap timer forgets a process that exited at
// exitedAt, in Unix seconds.
func forkReapAt(exitedAt int64) time.Time {
	return time.Unix(exitedAt, 0).Add(exitedProcessReapAge + time.Second)
}

// forkExited arms the reap timer for proc after it exited, when proc has a
// log. Without the timer only a list forgets processes, and a log would
// hold its file and quota until one runs.
func (m *manager) forkExited(proc *process) {
	if proc.fork == nil || proc.fork.log == nil {
		return
	}
	proc.mu.Lock()
	exitedAt := proc.exitedAt
	proc.mu.Unlock()
	if exitedAt == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.forkArmReapLocked(forkReapAt(*exitedAt))
}

// forkArmReapLocked makes the one reap timer of the manager fire at at,
// unless it fires sooner. The caller holds m.mu.
func (m *manager) forkArmReapLocked(at time.Time) {
	if m.closed || (!m.fork.reapAt.IsZero() && !at.Before(m.fork.reapAt)) {
		return
	}
	m.fork.reapAt = at
	d := m.clock.Until(at)
	if m.fork.reapTimer == nil {
		m.fork.reapTimer = m.clock.AfterFunc(d, m.forkReap, "agentproc", "reap")
		return
	}
	m.fork.reapTimer.Reset(d, "agentproc", "reap")
}

// forkReap forgets the processes that exited more than exitedProcessReapAge
// ago, as list does, and arms the timer for the next process with a log.
func (m *manager) forkReap() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fork.reapAt = time.Time{}
	if m.closed {
		return
	}
	now := m.clock.Now()
	var next time.Time
	for k, proc := range m.procs {
		proc.mu.Lock()
		running, exitedAt := proc.running, proc.exitedAt
		proc.mu.Unlock()
		if running || exitedAt == nil {
			continue
		}
		if now.Sub(time.Unix(*exitedAt, 0)) > exitedProcessReapAge {
			proc.forkForget()
			delete(m.procs, k)
			continue
		}
		if proc.fork == nil || proc.fork.log == nil {
			continue
		}
		if at := forkReapAt(*exitedAt); next.IsZero() || at.Before(next) {
			next = at
		}
	}
	if !next.IsZero() {
		m.forkArmReapLocked(next)
	}
}

// forkClose stops the reap timer and removes the logs of procs, once the
// manager is closed and procs are done.
func (m *manager) forkClose(procs []*process) {
	m.mu.Lock()
	if m.fork.reapTimer != nil {
		m.fork.reapTimer.Stop("agentproc", "reap")
	}
	m.mu.Unlock()
	forkRemoveLogs(procs)
}

// forkSweepJobLogs removes the job logs in the home directory that are
// older than forkJobLogLeftoverAge. Only files named after a job ID in the
// jobs directory of a chat count; it leaves links and other files alone.
func (m *manager) forkSweepJobLogs() {
	home, err := m.envInfo.HomeDir()
	if err != nil || home == "" {
		return
	}
	chats := filepath.Dir(filepath.Dir(forkChatJobLogDir(home, uuid.Nil)))
	entries, err := afero.ReadDir(m.fs, chats)
	if err != nil {
		return
	}
	before := m.clock.Now().Add(-forkJobLogLeftoverAge)
	for _, chat := range entries {
		if !chat.IsDir() {
			continue
		}
		chatID, err := uuid.Parse(chat.Name())
		if err != nil || chatID.String() != chat.Name() {
			continue
		}
		dir := forkChatJobLogDir(home, chatID)
		if !forkIsDir(m.fs, dir) {
			continue
		}
		logs, err := afero.ReadDir(m.fs, dir)
		if err != nil {
			continue
		}
		for _, f := range logs {
			name, ok := strings.CutSuffix(f.Name(), ".log")
			if !ok || !f.Mode().IsRegular() || !f.ModTime().Before(before) {
				continue
			}
			if id, err := uuid.Parse(name); err != nil || id.String() != name {
				continue
			}
			path := filepath.Join(dir, f.Name())
			if err := m.fs.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				m.logger.Warn(context.Background(), "failed to remove old job log", slog.F("path", path), slog.Error(err))
			}
		}
	}
}

// forkIsDir reports whether path is a directory and not a link to one.
func forkIsDir(fs afero.Fs, path string) bool {
	var fi os.FileInfo
	var err error
	if l, ok := fs.(afero.Lstater); ok {
		fi, _, err = l.LstatIfPossible(path)
	} else {
		fi, err = fs.Stat(path)
	}
	return err == nil && fi.IsDir()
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
		resp := codersdk.Response{Message: fmt.Sprintf("Process %q has no log.", id)}
		if cut := proc.fork.log.status().Cut; cut == workspacesdk.ForkJobLogCutEvicted {
			resp.Message = fmt.Sprintf("The log of process %q was evicted.", id)
			resp.Detail = cut
		}
		httpapi.Write(ctx, rw, http.StatusNotFound, resp)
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
