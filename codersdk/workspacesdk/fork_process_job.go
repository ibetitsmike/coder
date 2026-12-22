package workspacesdk

// This file is fork code for the Bash executor of #723. Upstream does not
// have it.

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
}
