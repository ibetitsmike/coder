package workspacesdk

// This file is fork code for the Bash executor of #723. Upstream does not
// have it.

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/tracing"
)

// Process tracking modes of ForkProcessJob.Tracking.
const (
	// ForkTrackingProcessGroup means the job runs while any process of its
	// process group runs, so children started with & or nohup belong to it.
	ForkTrackingProcessGroup = "process_group"
	// ForkTrackingRoot means only the shell is tracked, as for a process
	// started without a shell. Windows tracks only the root.
	ForkTrackingRoot = "root"
)

// ForkProcessJob is what a process started with StartProcessRequest.Shell
// reports beyond the upstream fields. Every field is empty for a process
// started without a shell, so its JSON does not change.
//
// A job's output wait returns when the shell exits, and ExitCode is then the
// exit code of the shell. With process group tracking, Running stays true
// while processes the shell started still run, and DescendantsRunning says
// so.
type ForkProcessJob struct {
	// Shell is the shell that runs the command: "bash", or "sh" when the
	// agent found no bash on its PATH.
	Shell string `json:"shell,omitempty"`
	// PID is the process ID of the shell, which is also the ID of the
	// job's process group.
	PID int `json:"pid,omitempty"`
	// Signal names the signal that ended the shell, such as "SIGKILL".
	Signal string `json:"signal,omitempty"`
	// DescendantsRunning reports that the shell exited and processes it
	// started still run.
	DescendantsRunning bool `json:"descendants_running,omitempty"`
	// Detached reports that the process group ended while a process
	// outside it still held the job's output open, which is how work that
	// left the job with setsid or setpgid shows. That work is not tracked
	// or stopped. Work that left the job and closed its output is not
	// seen.
	Detached bool `json:"detached,omitempty"`
	// Tracking is ForkTrackingProcessGroup or ForkTrackingRoot.
	Tracking string `json:"tracking,omitempty"`
	// Log is the log of a job that a chat started, or nil.
	Log *ForkJobLog `json:"log,omitempty"`
}

// Reasons a job log was cut, in ForkJobLog.Cut. The log keeps what was
// written before the cut and takes nothing after it. The process output
// is not affected.
const (
	// ForkJobLogCutJobBytes means the job wrote more than a job log holds.
	ForkJobLogCutJobBytes = "job_bytes"
	// ForkJobLogCutJobLines means the job wrote more lines than a job log
	// holds.
	ForkJobLogCutJobLines = "job_lines"
	// ForkJobLogCutChatQuota means the logs of the chat's jobs together
	// reached the quota of a chat.
	ForkJobLogCutChatQuota = "chat_quota"
	// ForkJobLogCutAgentQuota means the logs of all jobs of the agent
	// together reached the quota of the agent.
	ForkJobLogCutAgentQuota = "agent_quota"
	// ForkJobLogCutLowDisk means the disk of the log had too little free
	// space.
	ForkJobLogCutLowDisk = "low_disk"
	// ForkJobLogCutWriteFailed means the agent could not create or write
	// the log, for example because the disk is full.
	ForkJobLogCutWriteFailed = "write_failed"
	// ForkJobLogCutEvicted means the quota of a chat or of the agent
	// evicted the log of the exited job to make room for the logs of other
	// jobs. An evicted log reads as 404.
	ForkJobLogCutEvicted = "evicted"
)

// ForkJobLog describes the log of a job that a chat started. The log holds
// all output of the job, beyond the head and tail the process output keeps,
// up to its caps. The agent removes it when it forgets the process and when
// it shuts down. When a log needs room that its chat or the agent has no
// more of, the logs of exited jobs make room, oldest first.
type ForkJobLog struct {
	// Path is the log file on the workspace, or "" when no file was
	// created or the log was evicted.
	Path string `json:"path,omitempty"`
	// Bytes and Lines count what the log took. Lines counts newlines.
	Bytes int64 `json:"bytes"`
	Lines int64 `json:"lines"`
	// Cut is one of the ForkJobLogCut reasons when the log stopped taking
	// output, or "".
	Cut string `json:"cut,omitempty"`
}

// ForkReadJobLogResponse is a range of a job log.
type ForkReadJobLogResponse struct {
	// Data is the range. When more of the log follows, the range does not
	// split a character: it may end up to 3 bytes past the limit for a
	// character that starts it, and it is empty while a growing log holds
	// only part of its first character. Bytes that are not valid UTF-8
	// read as U+FFFD.
	Data string `json:"data"`
	// Offset is the offset of Data in the log, and NextOffset the offset
	// after it.
	Offset     int64 `json:"offset"`
	NextOffset int64 `json:"next_offset"`
	// Size is the size of the log when it was read.
	Size int64 `json:"size"`
	// Growing reports that the log may still take output: the job runs, or
	// a process it left holds its output. A log that is not growing is
	// final.
	Growing bool `json:"growing"`
	// Cut is the ForkJobLog.Cut of the log.
	Cut string `json:"cut,omitempty"`
}

// ForkJobLogConn is implemented by the AgentConn that DialAgent returns.
// Callers type-assert an AgentConn to it.
type ForkJobLogConn interface {
	ForkReadJobLog(ctx context.Context, id string, offset, limit int64) (ForkReadJobLogResponse, error)
}

var _ ForkJobLogConn = (*agentConn)(nil)

// ForkReadJobLog reads at most limit bytes from offset of the log of job id
// of the chat in the extra headers of the connection. A limit of 0 reads
// the agent's default. The agent answers a process without a log, and an
// agent without the route, with a *codersdk.Error carrying status 404.
func (c *agentConn) ForkReadJobLog(ctx context.Context, id string, offset, limit int64) (ForkReadJobLogResponse, error) {
	ctx, span := tracing.StartSpan(ctx)
	defer span.End()
	query := url.Values{}
	query.Set("offset", strconv.FormatInt(offset, 10))
	if limit != 0 {
		query.Set("limit", strconv.FormatInt(limit, 10))
	}
	res, err := c.apiRequest(ctx, http.MethodGet, agentAPIPath("/api/v0/processes/"+url.PathEscape(id)+"/fork-log", query), nil)
	if err != nil {
		return ForkReadJobLogResponse{}, xerrors.Errorf("do request: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return ForkReadJobLogResponse{}, readAgentError(res)
	}
	var resp ForkReadJobLogResponse
	if err := decodeAgentJSON(res, &resp); err != nil {
		return ForkReadJobLogResponse{}, xerrors.Errorf("decode response body: %w", err)
	}
	return resp, nil
}
