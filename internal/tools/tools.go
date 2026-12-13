// Package tools implements the workspace tools of a native agent: the
// command tools read, write, edit and bash, and the web tools fetch and
// search. The command tools' behaviour is modelled on pi's tools
// (badlogic/pi-mono); the code and the wording are roomd's own.
//
//   - Every command tool call runs one command: the agent's exec prefix, then
//     "sh", "-c" and a script roomd writes. The command runs wherever the
//     prefix puts it (a container, another user through sudo -u, a bwrap
//     sandbox), never as roomd's own user. Paths and other values are
//     single-quoted into the script; file content goes on stdin.
//   - Every script starts by changing to Workdir (when set), so relative
//     paths are relative to it. A Workdir that does not exist fails the call.
//   - read returns lines offset to offset+limit-1 (limit at most MaxReadLines),
//     numbered, and the file's line count. It stops early, at a whole line,
//     when the text would pass OutputMaxChars, and says which offset
//     continues. A file with a NUL byte in its first 8000 bytes is refused as
//     binary.
//   - write creates the parent directories and replaces the whole file.
//   - edit reads the file, replaces old with new when old occurs exactly
//     once, and writes it back. Otherwise it fails and names the number of
//     matches.
//   - bash runs a command and returns its exit code, stdout and stderr. A
//     non-zero exit code is a result, not an error. Its timeout defaults to
//     DefaultBashTimeout and is capped by MaxTimeout; when it passes, the
//     command's process group is killed and the result says so.
//   - Output over OutputMaxChars keeps its first and last part with a line
//     saying how many characters were cut. A tool result is the only place a
//     command's output reaches the model.
//   - The web tools run in roomd's process and need no exec. fetch GETs an
//     http(s) URL and returns its final URL, status, content type and
//     text: HTML becomes text (scripts, styles and the head dropped, blocks
//     on their own lines, links as "text (url)"); other text, JSON and XML
//     come back as they are; any other content type is an error. It
//     connects only to public addresses: its dialer refuses loopback,
//     private, link-local, CGNAT, unspecified and multicast addresses after
//     DNS resolution, redirects included, and it uses no proxy. It reads at
//     most FetchMaxBytes, follows at most FetchMaxRedirects redirects, and
//     cuts the text at OutputMaxChars, naming the offset that continues it.
//   - search asks the Searcher in Options (Brave here, or the ChatGPT
//     searcher of internal/native) and returns up to MaxSearchCount
//     results, numbered, as title, URL and snippet, then the search model's
//     answer when the backend writes one, marked as such.
//   - Call returns an error for a call that did nothing useful (bad
//     arguments, a missing file, an edit without exactly one match); its
//     message is written for the model.
package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ziliding/hermes-roomd/internal/agent"
)

// Tool names.
const (
	Read   = "read"
	Write  = "write"
	Edit   = "edit"
	Bash   = "bash"
	Fetch  = "fetch"
	Search = "search"
)

// Names lists every workspace tool.
var Names = []string{Read, Write, Edit, Bash, Fetch, Search}

// CommandTools are the tools that run a command through exec.
var CommandTools = []string{Read, Write, Edit, Bash}

// Limits.
const (
	// MaxReadLines is read's default and largest limit.
	MaxReadLines = 2000
	// DefaultOutputMaxChars is OutputMaxChars when it is left 0.
	DefaultOutputMaxChars = 16000
	// DefaultBashTimeout is a bash call's timeout when it names none.
	DefaultBashTimeout = 2 * time.Minute
	// MaxFileBytes is the largest file read and edit load.
	MaxFileBytes = 16 << 20
	// fileTimeout bounds one read, write or edit command.
	fileTimeout = time.Minute
)

// Options configure a Set.
type Options struct {
	Tools          []string      // the tools offered, a subset of Names
	Exec           []string      // the argv prefix every command runs through (required with a command tool)
	Workdir        string        // every command starts here ("" : where exec puts it)
	MaxTimeout     time.Duration // the largest bash timeout (0: no cap beyond the default)
	OutputMaxChars int           // 0: DefaultOutputMaxChars
	Search         Searcher      // required with search
}

// Set is one agent's workspace tools.
type Set struct {
	o   Options
	web *http.Client // fetch's: public addresses only
	// allowPrivate lets fetch reach any address, for tests against a local
	// server.
	allowPrivate bool
}

// New returns the tools in o.Tools. It fails when a command tool has no
// exec or exec's program is not found, and when search has no
// SearchOptions.
func New(o Options) (*Set, error) {
	for _, t := range o.Tools {
		if !slices.Contains(Names, t) {
			return nil, fmt.Errorf("tools: %q is not a workspace tool", t)
		}
	}
	if slices.ContainsFunc(o.Tools, func(t string) bool { return slices.Contains(CommandTools, t) }) {
		if len(o.Exec) == 0 {
			return nil, errors.New("tools: exec is required with read, write, edit or bash")
		}
		if _, err := exec.LookPath(o.Exec[0]); err != nil {
			return nil, fmt.Errorf("tools: exec: %w", err)
		}
	}
	if slices.Contains(o.Tools, Search) && o.Search == nil {
		return nil, errors.New("tools: search needs a Searcher")
	}
	if o.OutputMaxChars <= 0 {
		o.OutputMaxChars = DefaultOutputMaxChars
	}
	s := &Set{o: o}
	s.web = s.fetchClient()
	return s, nil
}

// Specs describes the tools, in the order of Options.Tools.
func (s *Set) Specs() []agent.ToolSpec {
	specs := make([]agent.ToolSpec, 0, len(s.o.Tools))
	for _, t := range s.o.Tools {
		specs = append(specs, s.spec(t))
	}
	return specs
}

// Has reports whether name is one of the set's tools.
func (s *Set) Has(name string) bool { return slices.Contains(s.o.Tools, name) }

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func num(desc string) map[string]any { return map[string]any{"type": "integer", "description": desc} }

func object(required []string, props map[string]any) map[string]any {
	return map[string]any{"type": "object", "required": required, "properties": props}
}

func (s *Set) spec(name string) agent.ToolSpec {
	switch name {
	case Read:
		return agent.ToolSpec{Name: Read,
			Description: fmt.Sprintf("Read a text file. Returns its lines, numbered, and how many lines it has. "+
				"Reads at most %d lines or %d characters per call; read a longer file in parts with offset and limit.",
				MaxReadLines, s.o.OutputMaxChars),
			Parameters: object([]string{"path"}, map[string]any{
				"path":   str("The file, absolute or relative to the working directory."),
				"offset": num("The first line to return, counted from 1. Default 1."),
				"limit":  num(fmt.Sprintf("The most lines to return. Default and maximum %d.", MaxReadLines)),
			})}
	case Write:
		return agent.ToolSpec{Name: Write,
			Description: "Write a file, replacing its whole content. Creates the file and its parent directories when they are missing.",
			Parameters: object([]string{"path", "content"}, map[string]any{
				"path":    str("The file, absolute or relative to the working directory."),
				"content": str("The file's complete new content."),
			})}
	case Edit:
		return agent.ToolSpec{Name: Edit,
			Description: "Replace one piece of text in a file. old must occur exactly once in the file: " +
				"include enough surrounding lines to make it unique. Read the file first to copy old exactly.",
			Parameters: object([]string{"path", "old", "new"}, map[string]any{
				"path": str("The file, absolute or relative to the working directory."),
				"old":  str("The exact text to replace, whitespace included."),
				"new":  str("The text to put in its place."),
			})}
	case Bash:
		most := "no maximum"
		if s.o.MaxTimeout > 0 {
			most = fmt.Sprintf("maximum %d", int(s.o.MaxTimeout.Seconds()))
		}
		return agent.ToolSpec{Name: Bash,
			Description: fmt.Sprintf("Run a shell command (sh -c) in the working directory. Returns the exit code, stdout and stderr. "+
				"Output over %d characters keeps its start and end. The command is killed when its timeout passes.", s.o.OutputMaxChars),
			Parameters: object([]string{"command"}, map[string]any{
				"command": str("The command line."),
				"timeout": num(fmt.Sprintf("Seconds before the command is killed. Default %d, %s.", int(DefaultBashTimeout.Seconds()), most)),
			})}
	case Fetch:
		return agent.ToolSpec{Name: Fetch,
			Description: fmt.Sprintf("Fetch a web page or other text over http(s) and return it as plain text, with links as text (url). "+
				"Returns at most %d characters per call; continue a longer text with offset. Reaches only the public internet.", s.o.OutputMaxChars),
			Parameters: object([]string{"url"}, map[string]any{
				"url":    str("The http or https URL."),
				"offset": num("The first character to return, counted from 0. Default 0; the result names the offset that continues it."),
			})}
	case Search:
		return agent.ToolSpec{Name: Search,
			Description: "Search the web. Returns the top results, each with its title, URL and a snippet. Fetch a result's URL to read the page.",
			Parameters: object([]string{"query"}, map[string]any{
				"query": str("What to search for, as you would type it into a search engine."),
				"count": num(fmt.Sprintf("How many results. Default %d, maximum %d.", DefaultSearchCount, MaxSearchCount)),
			})}
	}
	return agent.ToolSpec{Name: name}
}

// Call runs one tool call with its JSON arguments and returns its result.
// An error's message is meant for the model.
func (s *Set) Call(ctx context.Context, name, arguments string) (string, error) {
	if !s.Has(name) {
		return "", fmt.Errorf("there is no tool %q", name)
	}
	var args struct {
		Path    string `json:"path"`
		Offset  int    `json:"offset"`
		Limit   int    `json:"limit"`
		Content string `json:"content"`
		Old     string `json:"old"`
		New     string `json:"new"`
		Command string `json:"command"`
		Timeout int    `json:"timeout"`
		URL     string `json:"url"`
		Query   string `json:"query"`
		Count   int    `json:"count"`
	}
	if a := strings.TrimSpace(arguments); a != "" {
		if err := json.Unmarshal([]byte(a), &args); err != nil {
			return "", fmt.Errorf("the arguments are not valid JSON: %v", err)
		}
	}
	if (name == Read || name == Write || name == Edit) && strings.TrimSpace(args.Path) == "" {
		return "", errors.New("path is required")
	}
	switch name {
	case Fetch:
		if strings.TrimSpace(args.URL) == "" {
			return "", errors.New("url is required")
		}
		return s.fetch(ctx, args.URL, args.Offset)
	case Search:
		return s.search(ctx, args.Query, args.Count)
	case Read:
		return s.read(ctx, args.Path, args.Offset, args.Limit)
	case Write:
		return s.write(ctx, args.Path, args.Content)
	case Edit:
		return s.edit(ctx, args.Path, args.Old, args.New)
	default:
		return s.bash(ctx, args.Command, args.Timeout)
	}
}

func (s *Set) read(ctx context.Context, path string, offset, limit int) (string, error) {
	if offset < 0 || limit < 0 {
		return "", errors.New("offset and limit must be positive")
	}
	if offset == 0 {
		offset = 1
	}
	if limit == 0 || limit > MaxReadLines {
		limit = MaxReadLines
	}
	data, err := s.load(ctx, path)
	if err != nil {
		return "", err
	}
	if len(data) == 0 {
		return fmt.Sprintf("(%s is empty)", path), nil
	}
	if bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0 {
		return "", fmt.Errorf("%s looks like a binary file; inspect it with bash instead", path)
	}
	text := strings.ToValidUTF8(string(data), "�")
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	total := len(lines)
	if offset > total {
		return "", fmt.Errorf("offset %d is past the end of %s, which has %d lines", offset, path, total)
	}
	var b strings.Builder
	last := offset - 1
	for i := offset - 1; i < total && i < offset-1+limit; i++ {
		line := fmt.Sprintf("%6d\t%s\n", i+1, lines[i])
		if b.Len()+len(line) > s.o.OutputMaxChars {
			if b.Len() == 0 { // one line longer than the budget: cut it
				line = cutRunes(line, s.o.OutputMaxChars) + " [the rest of this line is cut]\n"
				b.WriteString(line)
				last = i + 1
			}
			break
		}
		b.WriteString(line)
		last = i + 1
	}
	if last < total {
		fmt.Fprintf(&b, "[lines %d-%d of %d; continue with offset=%d]", offset, last, total, last+1)
	} else {
		fmt.Fprintf(&b, "[lines %d-%d of %d; end of file]", offset, last, total)
	}
	return b.String(), nil
}

func (s *Set) write(ctx context.Context, path, content string) (string, error) {
	q := quote(path)
	res, err := s.run(ctx, fileTimeout, `mkdir -p -- "$(dirname -- `+q+`)" && cat > `+q, strings.NewReader(content), MaxFileBytes)
	if err != nil {
		return "", err
	}
	if res.code != 0 {
		return "", res.failure("writing " + path)
	}
	return fmt.Sprintf("Wrote %d bytes to %s.", len(content), path), nil
}

func (s *Set) edit(ctx context.Context, path, old, repl string) (string, error) {
	if old == "" {
		return "", errors.New("old is empty: give the exact text to replace")
	}
	data, err := s.load(ctx, path)
	if err != nil {
		return "", err
	}
	switch n := strings.Count(string(data), old); n {
	case 1:
	case 0:
		return "", fmt.Errorf("old was not found in %s (0 matches); read the file and copy the text exactly, whitespace included", path)
	default:
		return "", fmt.Errorf("old occurs %d times in %s; include more surrounding lines so it occurs exactly once", n, path)
	}
	out := strings.Replace(string(data), old, repl, 1)
	if _, err := s.write(ctx, path, out); err != nil {
		return "", err
	}
	return fmt.Sprintf("Replaced 1 occurrence in %s.", path), nil
}

// load returns a file's bytes, read through exec.
func (s *Set) load(ctx context.Context, path string) ([]byte, error) {
	res, err := s.run(ctx, fileTimeout, "cat -- "+quote(path), nil, MaxFileBytes)
	if err != nil {
		return nil, err
	}
	if res.code != 0 {
		return nil, res.failure("reading " + path)
	}
	if res.stdout.dropped > 0 {
		return nil, fmt.Errorf("%s is larger than %d bytes; inspect it with bash (head, tail, grep, sed -n)", path, MaxFileBytes)
	}
	return res.stdout.head.Bytes(), nil
}

func (s *Set) bash(ctx context.Context, command string, seconds int) (string, error) {
	if strings.TrimSpace(command) == "" {
		return "", errors.New("command is empty")
	}
	if seconds < 0 {
		return "", errors.New("timeout must be positive")
	}
	timeout := DefaultBashTimeout
	if seconds > 0 {
		timeout = time.Duration(seconds) * time.Second
	}
	if s.o.MaxTimeout > 0 && timeout > s.o.MaxTimeout {
		timeout = s.o.MaxTimeout
	}
	// Keep up to the whole budget from each end of each stream.
	res, err := s.run(ctx, timeout, command, nil, s.o.OutputMaxChars)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if res.timedOut {
		fmt.Fprintf(&b, "timed out after %v; the command was killed\n", timeout)
	} else {
		fmt.Fprintf(&b, "exit code: %d\n", res.code)
	}
	out, errOut := res.stdout.text(), res.stderr.text()
	outMax, errMax := split(s.o.OutputMaxChars, out.chars(), errOut.chars())
	if out.chars() > 0 {
		fmt.Fprintf(&b, "stdout:\n%s\n", strings.TrimSuffix(out.cut(outMax), "\n"))
	}
	if errOut.chars() > 0 {
		fmt.Fprintf(&b, "stderr:\n%s\n", strings.TrimSuffix(errOut.cut(errMax), "\n"))
	}
	if out.chars() == 0 && errOut.chars() == 0 {
		b.WriteString("(no output)\n")
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

// split shares budget between two outputs of a and b characters: each gets
// half, and what one does not need goes to the other.
func split(budget, a, b int) (int, int) {
	if a+b <= budget {
		return a, b
	}
	half := budget / 2
	switch {
	case a < half:
		return a, budget - a
	case b < half:
		return budget - b, b
	}
	return half, budget - half
}

// result is one finished command.
type result struct {
	code           int
	timedOut       bool
	stdout, stderr *capture
}

// failure describes a command that exited non-zero, from its stderr.
func (r result) failure(what string) error {
	msg := strings.TrimSpace(r.stderr.text().cut(500))
	if msg == "" {
		msg = fmt.Sprintf("exit code %d", r.code)
	}
	return fmt.Errorf("%s failed: %s", what, msg)
}

// run runs script through the exec prefix, in Workdir, with stdin, killing
// it after timeout. keep is how many bytes of each stream are kept from its
// start and from its end. An error means the command could not run at all,
// or ctx ended (the run was stopped).
func (s *Set) run(ctx context.Context, timeout time.Duration, script string, stdin io.Reader, keep int) (result, error) {
	if s.o.Workdir != "" {
		script = "cd -- " + quote(s.o.Workdir) + " || exit 1\n" + script
	}
	argv := append(slices.Clone(s.o.Exec), "sh", "-c", script)
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, argv[0], argv[1:]...)
	killGroup(cmd)
	cmd.WaitDelay = 2 * time.Second
	res := result{stdout: newCapture(keep), stderr: newCapture(keep)}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, res.stdout, res.stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return result{}, errors.New("the run was stopped")
	}
	var exitErr *exec.ExitError
	switch {
	case cctx.Err() != nil:
		res.timedOut, res.code = true, -1
	case errors.As(err, &exitErr):
		res.code = exitErr.ExitCode()
	case err != nil:
		return result{}, fmt.Errorf("could not run the command: %v", err)
	}
	return res, nil
}

// quote makes s one single-quoted shell word.
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// capture keeps the first and the last keep bytes written to it and counts
// the bytes dropped between them.
type capture struct {
	keep    int
	head    bytes.Buffer
	tail    []byte // the last keep bytes after head filled
	dropped int
}

func newCapture(keep int) *capture { return &capture{keep: keep} }

func (c *capture) Write(p []byte) (int, error) {
	n := len(p)
	if room := c.keep - c.head.Len(); room > 0 {
		take := min(room, len(p))
		c.head.Write(p[:take])
		p = p[take:]
	}
	if len(p) == 0 {
		return n, nil
	}
	c.tail = append(c.tail, p...)
	if over := len(c.tail) - c.keep; over > 0 {
		c.dropped += over
		c.tail = append(c.tail[:0], c.tail[over:]...)
	}
	return n, nil
}

// text is what was captured, with the dropped middle marked.
func (c *capture) text() output {
	if c.dropped == 0 {
		return output{s: strings.ToValidUTF8(c.head.String()+string(c.tail), "�")}
	}
	return output{
		head:    strings.ToValidUTF8(c.head.String(), "�"),
		tail:    strings.ToValidUTF8(string(c.tail), "�"),
		dropped: c.dropped,
	}
}

// output is a stream's text: whole in s, or a head and tail with dropped
// bytes between them.
type output struct {
	s          string
	head, tail string
	dropped    int
}

func (o output) chars() int {
	if o.dropped == 0 {
		return utf8.RuneCountInString(o.s)
	}
	return utf8.RuneCountInString(o.head) + utf8.RuneCountInString(o.tail) + o.dropped
}

// cut returns the text in at most about limit characters: the first and the
// last half, with a line saying how many characters were cut between them.
func (o output) cut(limit int) string {
	head, tail, dropped := o.s, "", 0
	if o.dropped > 0 {
		head, tail, dropped = o.head, o.tail, o.dropped
	}
	if dropped == 0 && utf8.RuneCountInString(head) <= limit {
		return head
	}
	hr, tr := []rune(head), []rune(tail)
	if dropped == 0 { // one string: split it in two
		hr, tr = hr[:len(hr)/2], hr[len(hr)/2:]
	}
	keepHead := limit / 2
	keepTail := limit - keepHead
	if len(hr) > keepHead {
		dropped += len(hr) - keepHead
		hr = hr[:keepHead]
	}
	if len(tr) > keepTail {
		dropped += len(tr) - keepTail
		tr = tr[len(tr)-keepTail:]
	}
	return string(hr) + fmt.Sprintf("\n[… %d characters cut …]\n", dropped) + string(tr)
}

func cutRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
