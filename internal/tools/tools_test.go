package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newSet returns every command tool, run locally through exec [env] in a
// fresh temporary working directory.
func newSet(t *testing.T, mod func(*Options)) (*Set, string) {
	t.Helper()
	dir := t.TempDir()
	o := Options{Tools: CommandTools, Exec: []string{"env"}, Workdir: dir, MaxTimeout: time.Minute}
	if mod != nil {
		mod(&o)
	}
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func call(t *testing.T, s *Set, name string, args map[string]any) (string, error) {
	t.Helper()
	b, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return s.Call(context.Background(), name, string(b))
}

func must(t *testing.T, s *Set, name string, args map[string]any) string {
	t.Helper()
	out, err := call(t, s, name, args)
	if err != nil {
		t.Fatalf("%s %v: %v", name, args, err)
	}
	return out
}

func TestNewNeedsExec(t *testing.T) {
	if _, err := New(Options{Tools: []string{Read}}); err == nil {
		t.Fatal("no exec: want an error")
	}
	if _, err := New(Options{Tools: []string{"browse"}, Exec: []string{"env"}}); err == nil {
		t.Fatal("an unknown tool: want an error")
	}
	if _, err := New(Options{Tools: []string{Fetch}}); err != nil {
		t.Fatalf("fetch alone needs no exec: %v", err)
	}
	if _, err := New(Options{Tools: []string{Search}}); err == nil {
		t.Fatal("search without a Searcher: want an error")
	}
}

func TestSpecsFollowTheConfiguredOrder(t *testing.T) {
	s, _ := newSet(t, func(o *Options) { o.Tools = []string{Bash, Read} })
	specs := s.Specs()
	if len(specs) != 2 || specs[0].Name != Bash || specs[1].Name != Read {
		t.Fatalf("specs %+v", specs)
	}
	if _, err := s.Call(context.Background(), Write, `{"path":"x","content":""}`); err == nil {
		t.Fatal("a tool outside the set: want an error")
	}
}

func TestReadPages(t *testing.T) {
	s, dir := newSet(t, nil)
	var lines []string
	for i := 1; i <= 2500; i++ {
		lines = append(lines, fmt.Sprintf("line %d", i))
	}
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.o.OutputMaxChars = 1 << 20 // pages by lines only

	out := must(t, s, Read, map[string]any{"path": "big.txt"})
	if !strings.HasPrefix(out, "     1\tline 1\n") || !strings.Contains(out, "  2000\tline 2000\n") || strings.Contains(out, "line 2001") {
		t.Fatalf("the first page holds lines 1-2000:\n%s", out[len(out)-200:])
	}
	if !strings.HasSuffix(out, "[lines 1-2000 of 2500; continue with offset=2001]") {
		t.Fatalf("footer: %q", out[len(out)-80:])
	}
	out = must(t, s, Read, map[string]any{"path": "big.txt", "offset": 2001})
	if !strings.HasPrefix(out, "  2001\tline 2001\n") || !strings.HasSuffix(out, "[lines 2001-2500 of 2500; end of file]") {
		t.Fatalf("second page: %q … %q", out[:30], out[len(out)-60:])
	}
	out = must(t, s, Read, map[string]any{"path": filepath.Join(dir, "big.txt"), "offset": 10, "limit": 2})
	if out != "    10\tline 10\n    11\tline 11\n[lines 10-11 of 2500; continue with offset=12]" {
		t.Fatalf("offset and limit, absolute path: %q", out)
	}
	if _, err := call(t, s, Read, map[string]any{"path": "big.txt", "offset": 2501}); err == nil || !strings.Contains(err.Error(), "2500 lines") {
		t.Fatalf("past the end: %v", err)
	}
	if _, err := call(t, s, Read, map[string]any{"path": "missing.txt"}); err == nil || !strings.Contains(err.Error(), "reading missing.txt failed") {
		t.Fatalf("missing file: %v", err)
	}
}

func TestReadStopsAtTheCharacterBudget(t *testing.T) {
	s, dir := newSet(t, func(o *Options) { o.OutputMaxChars = 100 })
	var lines []string
	for i := 1; i <= 50; i++ {
		lines = append(lines, "0123456789")
	}
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	out := must(t, s, Read, map[string]any{"path": "f"})
	// Each numbered line is 18 characters: five fit in 100.
	if !strings.HasSuffix(out, "[lines 1-5 of 50; continue with offset=6]") {
		t.Fatalf("budget: %q", out)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin"), []byte("a\x00b"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, s, Read, map[string]any{"path": "bin"}); err == nil || !strings.Contains(err.Error(), "binary") {
		t.Fatalf("binary: %v", err)
	}
}

func TestWriteCreatesDirectories(t *testing.T) {
	s, dir := newSet(t, nil)
	content := "it's \"quoted\" $HOME `x`\n"
	out := must(t, s, Write, map[string]any{"path": "a/b c/it's.txt", "content": content})
	if !strings.Contains(out, "Wrote 24 bytes") {
		t.Fatalf("result: %q", out)
	}
	got, err := os.ReadFile(filepath.Join(dir, "a", "b c", "it's.txt"))
	if err != nil || string(got) != content {
		t.Fatalf("file: %q %v", got, err)
	}
	must(t, s, Write, map[string]any{"path": "a/b c/it's.txt", "content": "short"})
	if got, _ := os.ReadFile(filepath.Join(dir, "a", "b c", "it's.txt")); string(got) != "short" {
		t.Fatalf("a second write replaces the file: %q", got)
	}
}

func TestEditNeedsExactlyOneMatch(t *testing.T) {
	s, dir := newSet(t, nil)
	path := filepath.Join(dir, "f.go")
	if err := os.WriteFile(path, []byte("a := 1\nb := 1\nc := 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, s, Edit, map[string]any{"path": "f.go", "old": "d := 3", "new": "x"}); err == nil || !strings.Contains(err.Error(), "0 matches") {
		t.Fatalf("no match: %v", err)
	}
	if _, err := call(t, s, Edit, map[string]any{"path": "f.go", "old": ":= 1", "new": "x"}); err == nil || !strings.Contains(err.Error(), "occurs 2 times") {
		t.Fatalf("two matches: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "a := 1\nb := 1\nc := 2\n" {
		t.Fatalf("a refused edit changes nothing: %q", got)
	}
	out := must(t, s, Edit, map[string]any{"path": "f.go", "old": "b := 1", "new": "b := 'b'"})
	if !strings.Contains(out, "Replaced 1 occurrence") {
		t.Fatalf("result: %q", out)
	}
	if got, _ := os.ReadFile(path); string(got) != "a := 1\nb := 'b'\nc := 2\n" {
		t.Fatalf("edited: %q", got)
	}
}

func TestBashReportsExitCodeAndStreams(t *testing.T) {
	s, dir := newSet(t, nil)
	out := must(t, s, Bash, map[string]any{"command": "pwd; echo oops >&2; exit 3"})
	want := "exit code: 3\nstdout:\n" + dir + "\nstderr:\noops"
	// macOS temp dirs may resolve through /private.
	if out != want && out != strings.Replace(want, dir, "/private"+dir, 1) {
		t.Fatalf("got %q, want %q", out, want)
	}
	if out := must(t, s, Bash, map[string]any{"command": "true"}); out != "exit code: 0\n(no output)" {
		t.Fatalf("no output: %q", out)
	}
	if _, err := call(t, s, Bash, map[string]any{"command": " "}); err == nil {
		t.Fatal("an empty command: want an error")
	}
}

func TestBashTimeoutKillsTheCommand(t *testing.T) {
	s, _ := newSet(t, func(o *Options) { o.MaxTimeout = time.Second })
	start := time.Now()
	out := must(t, s, Bash, map[string]any{"command": "echo started; sleep 30 & wait", "timeout": 60})
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("took %v: the timeout is capped at MaxTimeout", took)
	}
	if !strings.HasPrefix(out, "timed out after 1s; the command was killed\nstdout:\nstarted") {
		t.Fatalf("result: %q", out)
	}
}

func TestBashOutputKeepsHeadAndTail(t *testing.T) {
	s, _ := newSet(t, func(o *Options) { o.OutputMaxChars = 100 })
	out := must(t, s, Bash, map[string]any{"command": "echo START; seq 1 5000; echo END"})
	if !strings.Contains(out, "stdout:\nSTART\n") || !strings.HasSuffix(out, "\nEND") {
		t.Fatalf("head and tail: %q", out)
	}
	if !strings.Contains(out, "characters cut …]") {
		t.Fatalf("no cut line: %q", out)
	}
	if n := len(out); n > 250 {
		t.Fatalf("result is %d bytes, want about 100 characters of output", n)
	}
}

func TestStoppedRunIsAnError(t *testing.T) {
	s, _ := newSet(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := s.Call(ctx, Bash, `{"command":"sleep 30"}`); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("got %v", err)
	}
}

func TestWorkdirMustExist(t *testing.T) {
	s, dir := newSet(t, nil)
	s.o.Workdir = filepath.Join(dir, "nope")
	out := must(t, s, Bash, map[string]any{"command": "echo hi"})
	if !strings.HasPrefix(out, "exit code: 1") || strings.Contains(out, "hi") {
		t.Fatalf("result: %q", out)
	}
}
