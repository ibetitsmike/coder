// Package forkclicommand is fork code. It recognizes one literal
// `coder tool` command where coderd may not run a shell (#724): before a
// workspace is attached, during agent startup and for agents without shell
// access. It only parses. It never runs a shell, expands a word or reads the
// host, and it rejects every construct whose meaning would depend on one.
// The arguments it returns are the argv that bash passes for the same text.
package forkclicommand

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"mvdan.cc/sh/v3/syntax"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

const (
	// MaxCommandBytes bounds the command text, inline JSON included.
	MaxCommandBytes = 256 << 10
	// MaxArgs bounds the arguments after `coder tool`.
	MaxArgs = 256
)

// Errors never quote the command, because the command can hold the inline
// JSON input of a tool call.
func usageError(format string, args ...any) *forkclitool.Error {
	return forkclitool.NewError(forkclitool.ErrorUsage, fmt.Sprintf(format, args...))
}

func usageAt(pos syntax.Pos, what string) *forkclitool.Error {
	if pos.IsValid() {
		return usageError("%s at %d:%d; run one literal coder tool command", what, pos.Line(), pos.Col())
	}
	return usageError("%s; run one literal coder tool command", what)
}

// Parse returns the arguments that follow `coder tool` in command. It accepts
// exactly one simple command whose words are plain, single-quoted or
// double-quoted literals, so inline JSON works when it is quoted. Use
// ParseInvocation and ParseCall to parse the result like the CLI does, so
// neither --json - nor --json @file can read the host.
func Parse(command string) ([]string, error) {
	if len(command) > MaxCommandBytes {
		return nil, forkclitool.NewError(forkclitool.ErrorTooLarge,
			fmt.Sprintf("the command is longer than %d bytes", MaxCommandBytes))
	}
	if !utf8.ValidString(command) {
		return nil, usageAt(syntax.Pos{}, "the command is not valid UTF-8")
	}
	if strings.ContainsRune(command, 0) {
		return nil, usageAt(syntax.Pos{}, "the command contains a NUL byte")
	}

	parser := syntax.NewParser(syntax.Variant(syntax.LangBash), syntax.KeepComments(true))
	file, err := parser.Parse(strings.NewReader(command), "")
	if err != nil {
		// The parser's message can quote the command, so only the
		// position is kept.
		return nil, usageAt(errorPos(err), "the command is not valid shell syntax")
	}
	if len(file.Stmts) == 0 {
		return nil, usageAt(syntax.Pos{}, "the command is empty")
	}
	if len(file.Stmts) > 1 {
		return nil, usageAt(file.Stmts[1].Pos(), "a second command is not allowed")
	}
	if len(file.Last) > 0 {
		return nil, usageAt(file.Last[0].Pos(), "a comment is not allowed")
	}

	stmt := file.Stmts[0]
	switch {
	case len(stmt.Comments) > 0:
		return nil, usageAt(stmt.Comments[0].Pos(), "a comment is not allowed")
	case stmt.Negated:
		return nil, usageAt(stmt.Pos(), "negation with ! is not allowed")
	case stmt.Background, stmt.Coprocess, stmt.Disown:
		return nil, usageAt(stmt.Semicolon, "a background command is not allowed")
	case stmt.Semicolon.IsValid():
		return nil, usageAt(stmt.Semicolon, "a command separator is not allowed")
	case len(stmt.Redirs) > 0:
		return nil, usageAt(stmt.Redirs[0].Pos(), "a redirection is not allowed")
	}

	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok {
		return nil, usageAt(stmt.Pos(), commandKind(stmt.Cmd)+" is not allowed")
	}
	if len(call.Assigns) > 0 {
		return nil, usageAt(call.Assigns[0].Pos(), "an environment assignment is not allowed")
	}
	if len(call.Args) > MaxArgs+2 {
		return nil, forkclitool.NewError(forkclitool.ErrorTooLarge,
			fmt.Sprintf("the command has more than %d arguments after coder tool", MaxArgs))
	}

	args := make([]string, 0, len(call.Args))
	for _, word := range call.Args {
		arg, err := literal(word)
		if err != nil {
			return nil, err
		}
		args = append(args, arg)
	}
	if len(args) < 2 || args[0] != "coder" || args[1] != "tool" {
		return nil, usageAt(stmt.Pos(), "the command must start with coder tool")
	}
	return args[2:], nil
}

// CalledTools returns the third word of every command in command, at any
// depth, whose first three words are the literals coder, tool and that word.
// It lets a caller reject a tool that must run alone when it appears inside
// a larger command. It never admits anything: a call through another
// program or a name built by expansion is not found, so the dispatcher must
// still refuse such a tool. A command that does not parse, or is longer than
// MaxCommandBytes, has none, so a caller must refuse those on its own.
func CalledTools(command string) []string {
	if len(command) > MaxCommandBytes {
		return nil
	}
	parser := syntax.NewParser(syntax.Variant(syntax.LangBash))
	file, err := parser.Parse(strings.NewReader(command), "")
	if err != nil {
		return nil
	}
	var names []string
	syntax.Walk(file, func(node syntax.Node) bool {
		call, ok := node.(*syntax.CallExpr)
		if !ok || len(call.Args) < 3 {
			return true
		}
		var words [3]string
		for i := range words {
			word, err := literal(call.Args[i])
			if err != nil {
				return true
			}
			words[i] = word
		}
		if words[0] == "coder" && words[1] == "tool" {
			names = append(names, words[2])
		}
		return true
	})
	return names
}

func errorPos(err error) syntax.Pos {
	if perr, ok := errors.AsType[syntax.ParseError](err); ok {
		return perr.Pos
	}
	if lerr, ok := errors.AsType[syntax.LangError](err); ok {
		return lerr.Pos
	}
	return syntax.Pos{}
}

func commandKind(cmd syntax.Command) string {
	switch cmd.(type) {
	case *syntax.BinaryCmd:
		return "a pipe or command list"
	case *syntax.Subshell, *syntax.Block:
		return "a command group"
	case *syntax.FuncDecl:
		return "a function definition"
	case *syntax.DeclClause:
		return "a declaration"
	case *syntax.TimeClause:
		return "time"
	default:
		return "a compound command"
	}
}

// literal removes the quoting of word like bash does. It rejects any part
// that bash would expand.
func literal(word *syntax.Word) (string, error) {
	var b strings.Builder
	for _, part := range word.Parts {
		switch part := part.(type) {
		case *syntax.Lit:
			if err := unquoted(&b, part); err != nil {
				return "", err
			}
		case *syntax.SglQuoted:
			if part.Dollar {
				return "", usageAt(part.Pos(), "$'' quoting is not allowed")
			}
			_, _ = b.WriteString(part.Value)
		case *syntax.DblQuoted:
			if part.Dollar {
				return "", usageAt(part.Pos(), `$"" quoting is not allowed`)
			}
			for _, inner := range part.Parts {
				lit, ok := inner.(*syntax.Lit)
				if !ok {
					return "", usageAt(inner.Pos(), partKind(inner)+" is not allowed")
				}
				if err := doubleQuoted(&b, lit); err != nil {
					return "", err
				}
			}
		default:
			return "", usageAt(part.Pos(), partKind(part)+" is not allowed")
		}
	}
	return b.String(), nil
}

func partKind(part syntax.WordPart) string {
	switch part.(type) {
	case *syntax.ParamExp:
		return "a parameter expansion"
	case *syntax.CmdSubst:
		return "a command substitution"
	case *syntax.ArithmExp:
		return "an arithmetic expansion"
	case *syntax.ProcSubst:
		return "a process substitution"
	case *syntax.ExtGlob:
		return "a glob pattern"
	case *syntax.BraceExp:
		return "a brace expansion"
	default:
		return "this syntax"
	}
}

// unquotedSpecial holds the characters that bash may expand in an unquoted
// word: globs, braces, tildes and dollars. Quote them to pass them literally.
const unquotedSpecial = "*?[]{}~$"

// unquoted writes an unquoted literal, where a backslash quotes the next
// character and a backslash before a newline joins lines.
func unquoted(b *strings.Builder, lit *syntax.Lit) error {
	value := lit.Value
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case c == '\\':
			if i+1 == len(value) {
				return usageAt(lit.Pos(), "a trailing backslash is not allowed")
			}
			i++
			if value[i] != '\n' {
				_ = b.WriteByte(value[i])
			}
		case strings.IndexByte(unquotedSpecial, c) >= 0:
			return usageAt(lit.Pos(), fmt.Sprintf("an unquoted %q is not allowed", c))
		default:
			_ = b.WriteByte(c)
		}
	}
	return nil
}

// doubleQuoted writes a literal from inside double quotes, where a backslash
// quotes only $, `, ", \ and a newline. The parser turns every expansion
// into its own part, so a dollar here is literal, but it is rejected anyway
// to keep the accepted language small.
func doubleQuoted(b *strings.Builder, lit *syntax.Lit) error {
	value := lit.Value
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case c == '\\' && i+1 < len(value) && strings.IndexByte("$`\"\\\n", value[i+1]) >= 0:
			i++
			if value[i] != '\n' {
				_ = b.WriteByte(value[i])
			}
		case c == '$' || c == '`':
			return usageAt(lit.Pos(), fmt.Sprintf("an unescaped %q is not allowed", c))
		default:
			_ = b.WriteByte(c)
		}
	}
	return nil
}
