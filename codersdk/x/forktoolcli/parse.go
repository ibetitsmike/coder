package forktoolcli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// Kind is what a coder tool invocation does.
type Kind string

const (
	KindHelp   Kind = "help"
	KindList   Kind = "list"
	KindWhoami Kind = "whoami"
	// KindTool calls a tool or shows its help. Which one depends on its
	// schema, so ParseCall decides.
	KindTool Kind = "tool"
)

// Output is the format of stdout.
type Output string

const (
	OutputText Output = "text"
	OutputJSON Output = "json"
)

// Invocation is a coder tool command line before the tool's schema is known.
type Invocation struct {
	Kind Kind
	// Tool is the model-facing name for KindTool.
	Tool string
	// Args follow the subcommand or the tool name.
	Args []string
}

// Options are the coder tool flags.
type Options struct {
	Output   Output
	Help     bool
	NoAttach bool
}

// Inputs are the sources --json may read. A nil source is denied, so a
// restricted caller passes Inputs{} and the parser touches nothing on the
// host.
type Inputs struct {
	// Stdin serves --json -.
	Stdin io.Reader
	// Open serves --json @file.
	Open func(name string) (io.ReadCloser, error)
	// MaxBytes bounds what one source may hold.
	MaxBytes int64
}

// Call is a parsed tool invocation.
type Call struct {
	Options
	// Input is a JSON object. It is nil when Help is set.
	Input json.RawMessage
}

func usageError(format string, args ...any) *forkclitool.Error {
	return forkclitool.NewError(forkclitool.ErrorUsage, fmt.Sprintf(format, args...))
}

// ParseInvocation finds the subcommand or tool name.
func ParseInvocation(args []string) (Invocation, error) {
	if len(args) == 0 {
		return Invocation{Kind: KindHelp}, nil
	}
	switch first, rest := args[0], args[1:]; first {
	case "--help", "-h":
		return Invocation{Kind: KindHelp, Args: rest}, nil
	case "help":
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			return Invocation{Kind: KindTool, Tool: rest[0], Args: append([]string{"--help"}, rest[1:]...)}, nil
		}
		return Invocation{Kind: KindHelp, Args: rest}, nil
	case "list":
		return Invocation{Kind: KindList, Args: rest}, nil
	case "whoami":
		return Invocation{Kind: KindWhoami, Args: rest}, nil
	default:
		if strings.HasPrefix(first, "-") {
			return Invocation{}, usageError("%s must follow a subcommand or a tool name: coder tool list|whoami|<tool> [flags]", first)
		}
		return Invocation{Kind: KindTool, Tool: first, Args: rest}, nil
	}
}

// ParseOptions parses the flags of help, list and whoami.
func ParseOptions(args []string) (Options, error) {
	p := parser{options: Options{Output: OutputText}}
	p.scan(args, false)
	if p.err != nil && !p.options.Help {
		return Options{}, p.err
	}
	return p.options, nil
}

// ParseCall parses a tool's flags against its input schema. With --help
// it reads no input and ignores other mistakes, so help always works.
func ParseCall(schema json.RawMessage, args []string, in Inputs) (Call, error) {
	flags, err := SchemaFlags(schema)
	if err != nil {
		return Call{}, forkclitool.NewError(forkclitool.ErrorInternal, err.Error())
	}
	p := parser{
		options:  Options{Output: OutputText},
		flags:    map[string]Flag{},
		jsonOnly: map[string]string{},
		values:   map[string]json.RawMessage{},
		lists:    map[string][]json.RawMessage{},
	}
	for _, flag := range flags {
		if flag.JSONOnly == "" {
			p.flags[flag.Name] = flag
		} else {
			p.jsonOnly[flag.Name] = flag.JSONOnly
		}
	}
	p.scan(args, true)
	if p.options.Help {
		return Call{Options: p.options}, nil
	}
	if p.err != nil {
		return Call{}, p.err
	}

	object := map[string]json.RawMessage{}
	if p.seen["json"] {
		object, err = readObject(p.source, in)
		if err != nil {
			return Call{}, err
		}
	}
	for name, value := range p.values {
		object[name] = value
	}
	for name, values := range p.lists {
		raw, err := json.Marshal(values)
		if err != nil {
			return Call{}, usageError("--%s: %s", name, err)
		}
		object[name] = raw
	}
	input, err := json.Marshal(object)
	if err != nil {
		return Call{}, usageError("encode the input: %s", err)
	}
	return Call{Options: p.options, Input: input}, nil
}

type parser struct {
	options Options
	flags   map[string]Flag
	// jsonOnly maps fields without a flag to the reason.
	jsonOnly map[string]string
	values   map[string]json.RawMessage
	lists    map[string][]json.RawMessage
	// source is the --json argument.
	source string
	seen   map[string]bool
	err    error
}

func (p *parser) fail(err error) {
	if p.err == nil {
		p.err = err
	}
}

// once rejects a repeated flag.
func (p *parser) once(name string) bool {
	if p.seen == nil {
		p.seen = map[string]bool{}
	}
	if p.seen[name] {
		p.fail(usageError("--%s is set more than once", name))
		return false
	}
	p.seen[name] = true
	return true
}

func (p *parser) scan(args []string, tool bool) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-h" {
			p.options.Help = true
			continue
		}
		body, ok := strings.CutPrefix(arg, "--")
		if !ok || body == "" {
			p.fail(usageError("unexpected argument %q: tool input is set with --<field> flags or --json", arg))
			continue
		}
		name, inline, hasInline := strings.Cut(body, "=")
		// value returns the flag's value, inline or the next argument.
		value := func() (string, bool) {
			if hasInline {
				return inline, true
			}
			if i+1 < len(args) {
				i++
				return args[i], true
			}
			p.fail(usageError("--%s needs a value", name))
			return "", false
		}

		switch {
		case name == "help":
			p.options.Help = true
			continue
		case name == "output":
			if v, ok := value(); ok && p.once(name) {
				switch Output(v) {
				case OutputText, OutputJSON:
					p.options.Output = Output(v)
				default:
					p.fail(usageError("--output must be text or json, not %q", v))
				}
			}
			continue
		case !tool:
			p.fail(usageError("unknown flag --%s", name))
			continue
		case name == "no-attach":
			if hasInline {
				p.fail(usageError("--no-attach takes no value"))
			}
			p.options.NoAttach = true
			continue
		case name == "json":
			if v, ok := value(); ok && p.once(name) {
				p.source = v
			}
			continue
		}

		if reason, ok := p.jsonOnly[name]; ok {
			p.fail(usageError("the field %q is set only through --json, because %s", name, reason))
			continue
		}
		flag, ok := p.flags[name]
		negated := false
		if base, isNegation := strings.CutPrefix(name, "no-"); isNegation && !ok {
			if baseFlag, isBool := p.flags[base]; isBool && baseFlag.Type == FlagBoolean && !baseFlag.Repeated {
				flag, ok, negated = baseFlag, true, true
			}
		}
		if !ok {
			p.fail(usageError("unknown flag --%s; run coder tool <name> --help for the tool's flags", name))
			continue
		}

		if flag.Type == FlagBoolean && !flag.Repeated {
			raw := "true"
			switch {
			case negated && hasInline:
				p.fail(usageError("--%s takes no value", name))
				continue
			case negated:
				raw = "false"
			case hasInline:
				raw = inline
			case i+1 < len(args) && (args[i+1] == "true" || args[i+1] == "false"):
				i++
				raw = args[i]
			}
			if raw != "true" && raw != "false" {
				p.fail(usageError("--%s must be true or false, not %q", flag.Name, raw))
				continue
			}
			if p.once(flag.Name) {
				p.values[flag.Name] = json.RawMessage(raw)
			}
			continue
		}

		v, ok := value()
		if !ok {
			continue
		}
		raw, err := encodeValue(flag, v)
		if err != nil {
			p.fail(err)
			continue
		}
		if flag.Repeated {
			p.lists[flag.Name] = append(p.lists[flag.Name], raw)
			continue
		}
		if p.once(flag.Name) {
			p.values[flag.Name] = raw
		}
	}
}

var (
	integerPattern = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)
	numberPattern  = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)
)

// encodeValue turns one flag value into JSON of the flag's type.
func encodeValue(flag Flag, v string) (json.RawMessage, error) {
	switch flag.Type {
	case FlagString:
		if !utf8.ValidString(v) {
			return nil, usageError("--%s is not valid UTF-8", flag.Name)
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, usageError("--%s: %s", flag.Name, err)
		}
		return raw, nil
	case FlagInteger:
		if !integerPattern.MatchString(v) {
			return nil, usageError("--%s must be an integer, not %q", flag.Name, v)
		}
		return json.RawMessage(v), nil
	case FlagNumber:
		if !numberPattern.MatchString(v) {
			return nil, usageError("--%s must be a number, not %q", flag.Name, v)
		}
		return json.RawMessage(v), nil
	case FlagBoolean:
		if v != "true" && v != "false" {
			return nil, usageError("--%s must be true or false, not %q", flag.Name, v)
		}
		return json.RawMessage(v), nil
	default:
		raw := json.RawMessage(strings.TrimSpace(v))
		if !json.Valid(raw) {
			return nil, usageError("--%s takes a JSON value, and %q is not valid JSON", flag.Name, v)
		}
		if !utf8.Valid(raw) {
			return nil, usageError("--%s is not valid UTF-8", flag.Name)
		}
		return raw, nil
	}
}

// readObject reads the --json argument: an inline object, - for stdin, or
// @path for a file.
func readObject(source string, in Inputs) (map[string]json.RawMessage, error) {
	var (
		data []byte
		err  error
		what = "--json"
	)
	switch {
	case source == "-":
		if in.Stdin == nil {
			return nil, usageError("--json - is not available here: stdin cannot be read")
		}
		what = "stdin"
		data, err = readBounded(in.Stdin, in.MaxBytes)
	case strings.HasPrefix(source, "@"):
		name := strings.TrimPrefix(source, "@")
		if in.Open == nil {
			return nil, usageError("--json @file is not available here: files cannot be read")
		}
		if name == "" {
			return nil, usageError("--json @ needs a file name")
		}
		what = name
		var file io.ReadCloser
		file, err = in.Open(name)
		if err != nil {
			return nil, usageError("--json: %s", err)
		}
		data, err = readBounded(file, in.MaxBytes)
		_ = file.Close()
	default:
		data, err = readBounded(strings.NewReader(source), in.MaxBytes)
	}
	if err != nil {
		if cerr, ok := errors.AsType[*forkclitool.Error](err); ok {
			return nil, cerr
		}
		return nil, forkclitool.NewError(forkclitool.ErrorToolFailed, fmt.Sprintf("read %s: %s", what, err))
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, usageError("%s is empty; it must hold a JSON object", what)
	}
	if !utf8.Valid(data) {
		return nil, usageError("%s is not valid UTF-8", what)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	var object map[string]json.RawMessage
	if err := decoder.Decode(&object); err != nil || object == nil {
		return nil, usageError("%s must hold a JSON object", what)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, usageError("%s has data after the JSON object", what)
	}
	return object, nil
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	if limit <= 0 {
		limit = forkclitool.MaxHelloBytes
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, forkclitool.NewError(forkclitool.ErrorTooLarge, fmt.Sprintf("the input is larger than %d bytes", limit))
	}
	return data, nil
}
