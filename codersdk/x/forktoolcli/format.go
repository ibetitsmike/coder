package forktoolcli

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// generalHelp needs no bridge, so it works anywhere.
const generalHelp = `Usage: coder tool <command> [flags]

Call the tools of the Coder Agents chat that started this bash call.

Commands:
  list            List the tools this call may use.
  whoami          Show the grant of this call.
  <tool> [flags]  Call a tool. Set its input with --<field> flags or --json.
  <tool> --help   Show the flags of a tool, built from its input schema.

Flags:
  --output text|json       The format of stdout. json prints the whole result.
  --json <object|-|@file>  The tool input as a JSON object, inline, from stdin
                           (-) or from a file (@file). Field flags override it.
  --no-attach              Save the files a tool returns to the chat without
                           showing them to the model.
  --help                   Show help.

Exit codes:
  0  The tool completed.
  1  The tool failed, was denied or canceled, or its outcome is unknown.
  2  The command line or the input was wrong.

Results go to stdout. Notices, attachments and errors go to stderr.

coder tool works only inside a Coder Agents bash call, through ` + EnvBridge + `.
It never uses a Coder login or session token.
`

// WriteHelp writes the help of coder tool itself.
func WriteHelp(w io.Writer) error {
	_, err := io.WriteString(w, generalHelp)
	return err
}

// writeJSON writes one value as indented JSON.
func writeJSON(w io.Writer, value any) error {
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

// ListedTools returns the tools coder tool can call, sorted by name.
func ListedTools(list forkclitool.ListResult) forkclitool.ListResult {
	tools := make([]forkclitool.ToolSummary, 0, len(list.Tools))
	for _, tool := range list.Tools {
		if tool.Disposition.Listed() {
			tools = append(tools, tool)
		}
	}
	slices.SortFunc(tools, func(a, b forkclitool.ToolSummary) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.ID, b.ID))
	})
	list.Tools = tools
	return list
}

// WriteList writes the output of coder tool list. Only tools coder tool
// can call are shown.
func WriteList(w io.Writer, output Output, list forkclitool.ListResult) error {
	list = ListedTools(list)
	if output == OutputJSON {
		return writeJSON(w, list)
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, tool := range list.Tools {
		_, _ = fmt.Fprintf(tw, "%s\t%s\n", tool.Name, firstLine(tool.Summary))
	}
	return tw.Flush()
}

// WriteWhoami writes the output of coder tool whoami.
func WriteWhoami(w io.Writer, output Output, whoami forkclitool.Whoami) error {
	if output == OutputJSON {
		return writeJSON(w, whoami)
	}
	grant := whoami.Grant
	capabilities := make([]string, 0, len(whoami.Capabilities))
	for _, capability := range whoami.Capabilities {
		capabilities = append(capabilities, string(capability))
	}
	tw := tabwriter.NewWriter(w, 0, 0, 1, ' ', 0)
	for _, row := range [][2]string{
		{"actor_id", grant.ActorID.String()},
		{"organization_id", grant.OrganizationID.String()},
		{"chat_id", grant.ChatID.String()},
		{"agent_id", grant.AgentID.String()},
		{"workspace_id", grant.WorkspaceID.String()},
		{"process_id", grant.ProcessID},
		{"parent_call_id", grant.ParentCallID},
		{"policy_digest", grant.PolicyDigest},
		{"expires_at", grant.ExpiresAt.UTC().Format(time.RFC3339)},
		{"capabilities", strings.Join(capabilities, ", ")},
	} {
		_, _ = fmt.Fprintf(tw, "%s:\t%s\n", row[0], row[1])
	}
	return tw.Flush()
}

// WriteToolHelp writes the help of one tool, with flags built from its
// input schema.
func WriteToolHelp(w io.Writer, output Output, describe forkclitool.DescribeResult) error {
	if output == OutputJSON {
		return writeJSON(w, describe)
	}
	flags, err := SchemaFlags(describe.InputSchema)
	if err != nil {
		return err
	}
	tool := describe.Tool
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "Usage: coder tool %s [flags]\n\n", tool.Name)
	if text := strings.TrimSpace(cmp.Or(describe.Description, tool.Summary)); text != "" {
		_, _ = fmt.Fprintf(&b, "%s\n\n", text)
	}
	_, _ = fmt.Fprintf(&b, "Tool: %s (source %s, %s)\n", tool.ID, tool.Source, tool.Disposition)

	var jsonOnly []Flag
	_, _ = b.WriteString("\nInput flags:\n")
	count := 0
	for _, flag := range flags {
		if flag.JSONOnly != "" {
			jsonOnly = append(jsonOnly, flag)
			continue
		}
		count++
		_, _ = fmt.Fprintf(&b, "  %s\n", flagUsage(flag))
		if flag.Description != "" {
			_, _ = fmt.Fprintf(&b, "      %s\n", indent(flag.Description, "      "))
		}
	}
	if count == 0 {
		_, _ = b.WriteString("  (none)\n")
	}
	if len(jsonOnly) > 0 {
		_, _ = b.WriteString("\nFields set only through --json:\n")
		for _, flag := range jsonOnly {
			_, _ = fmt.Fprintf(&b, "  %q (%s%s): %s\n", flag.Name, flag.Type, flagNotes(flag), flag.JSONOnly)
		}
	}
	_, _ = b.WriteString(`
coder tool flags:
  --json <object|-|@file>  The input as a JSON object, inline, from stdin (-)
                           or from a file (@file). Field flags override it.
  --output text|json       The format of stdout.
  --no-attach              Save the files the tool returns to the chat without
                           showing them to the model.
  --help                   Show this help.
`)
	_, err = io.WriteString(w, b.String())
	return err
}

func flagUsage(flag Flag) string {
	var usage string
	switch {
	case flag.Type == FlagBoolean && !flag.Repeated && slices.Contains(reservedFlags, "no-"+flag.Name):
		// --no-attach is a coder tool flag, so it cannot negate.
		usage = fmt.Sprintf("--%s[=true|false]", flag.Name)
	case flag.Type == FlagBoolean && !flag.Repeated:
		usage = fmt.Sprintf("--%s, --no-%s", flag.Name, flag.Name)
	default:
		usage = fmt.Sprintf("--%s %s", flag.Name, flag.Type)
	}
	return usage + flagNotes(flag)
}

func flagNotes(flag Flag) string {
	var notes []string
	if flag.Required {
		notes = append(notes, "required")
	}
	if flag.Repeated {
		notes = append(notes, "repeatable")
	}
	if len(flag.Enum) > 0 {
		notes = append(notes, "one of "+strings.Join(flag.Enum, ", "))
	}
	if len(notes) == 0 {
		return ""
	}
	return " (" + strings.Join(notes, "; ") + ")"
}

// WriteResult writes a call result. The tool's output goes to stdout and
// everything else to stderr, so a pipe gets only the output.
func WriteResult(stdout, stderr io.Writer, output Output, result forkclitool.CallResult) error {
	for _, notice := range result.Notices {
		_, _ = fmt.Fprintf(stderr, "notice: %s\n", notice)
	}
	if output == OutputJSON {
		if err := writeJSON(stdout, result); err != nil {
			return err
		}
	} else {
		for _, content := range result.Content {
			if err := writeContent(stdout, content); err != nil {
				return err
			}
		}
		for _, attachment := range result.Attachments {
			_, _ = fmt.Fprintln(stderr, attachment.Summary())
		}
	}
	if message := resultMessage(result); message != "" {
		_, _ = fmt.Fprintf(stderr, "coder tool: %s\n", message)
	}
	return nil
}

func writeContent(w io.Writer, content forkclitool.Content) error {
	switch content.Type {
	case "json":
		var compact bytes.Buffer
		if err := json.Compact(&compact, content.JSON); err != nil {
			return xerrors.Errorf("the tool returned invalid JSON content: %w", err)
		}
		_ = compact.WriteByte('\n')
		_, err := w.Write(compact.Bytes())
		return err
	default:
		text := content.Text
		if !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		_, err := io.WriteString(w, text)
		return err
	}
}

// resultMessage explains a call that did not complete.
func resultMessage(result forkclitool.CallResult) string {
	if result.Status == forkclitool.CallCompleted {
		return ""
	}
	var message string
	switch result.Status {
	case forkclitool.CallUncertain:
		message = "the outcome of the call is unknown, so it was not retried"
	case forkclitool.CallCanceled:
		message = "the call was canceled"
	case forkclitool.CallDenied:
		message = "the call was denied"
	default:
		message = "the call failed"
	}
	if result.Error != nil {
		message += ": " + result.Error.Error()
	}
	return message
}

// ResultExitCode maps a call result to the exit code of coder tool.
func ResultExitCode(result forkclitool.CallResult) int {
	switch {
	case result.Status == forkclitool.CallCompleted:
		return forkclitool.ExitOK
	case result.Status == forkclitool.CallError && result.Error != nil:
		return result.Error.Code.ExitCode()
	default:
		return forkclitool.ExitToolError
	}
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(line)
}

func indent(s, prefix string) string {
	return strings.ReplaceAll(strings.TrimSpace(s), "\n", "\n"+prefix)
}
