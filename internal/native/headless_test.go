package native

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ziliding/hermes-roomd/internal/native/nativetest"
	"github.com/ziliding/hermes-roomd/internal/tasks"
	"github.com/ziliding/hermes-roomd/internal/tools"
	"github.com/ziliding/hermes-roomd/internal/tracing"
	"github.com/ziliding/hermes-roomd/internal/tracing/tracingtest"
	"github.com/ziliding/hermes-roomd/internal/transcript"
)

// headlessFixture is a tasks.Manager whose one worker, general, is a
// headless native agent with every workspace tool, run locally through
// exec [env] in a temporary directory, against the fake model server.
type headlessFixture struct {
	srv   *nativetest.Server
	store *transcript.Store
	m     *tasks.Manager
	dir   string

	mu    sync.Mutex
	ended map[string]transcript.Task
}

func newHeadless(t *testing.T, store *transcript.Store) *headlessFixture {
	t.Helper()
	if store == nil {
		var err error
		if store, err = transcript.Open(context.Background(), ":memory:"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
	}
	f := &headlessFixture{srv: nativetest.New(t), store: store, dir: t.TempDir(), ended: map[string]transcript.Task{}}
	ws, err := tools.New(tools.Options{Tools: tools.CommandTools, Exec: []string{"env"}, Workdir: f.dir, MaxTimeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	r := New(Options{Client: NewClient(f.srv.URL, "k", "worker-model"), History: store, Persona: "You are a careful helper.",
		MaxMessages: 60, DropTo: 30, Bot: "general", MaxToolRounds: 10, Workspace: ws, Headless: true})
	f.m = tasks.New(tasks.Options{Store: store, PollEvery: 5 * time.Millisecond, InlineChars: 200, MaxChars: 400,
		Workers: map[string]tasks.Worker{"general": {Name: "general", Description: "General helper",
			Instructions: "Work in the current directory.", Timeout: time.Minute, Runner: r}}})
	f.m.OnEnd(func(t transcript.Task) {
		f.mu.Lock()
		f.ended[t.ID] = t
		f.mu.Unlock()
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); f.m.Wait() })
	if err := f.m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *headlessFixture) waitEnd(t *testing.T, id string) transcript.Task {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		task, ok := f.ended[id]
		f.mu.Unlock()
		if ok {
			return task
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("task %s did not end", id)
	return transcript.Task{}
}

var eveMeta = tasks.RunMeta{RoomID: "!r:example.com", BotKey: "eve", BotName: "Eve", UserName: "Alex",
	ReplyTo: "$ask", Request: "write me a note", RequestFrom: "Alex"}

// A delegated task runs on a headless native agent: its tool calls run
// through exec in the workdir, its final message is the task's report, a
// NEEDS_INPUT line ends it needs_input, and a task naming its session
// continues it with the earlier tool calls in its history.
func TestHeadlessTaskEndToEnd(t *testing.T) {
	f := newHeadless(t, nil)
	f.srv.Handle = func(n int, r nativetest.Request) nativetest.Reply {
		switch n {
		case 1:
			return nativetest.Reply{ToolCalls: []nativetest.ToolCall{{ID: "c1", Name: "write",
				Arguments: `{"path":"notes/todo.txt","content":"buy milk\n"}`}}}
		case 2:
			return nativetest.Reply{ToolCalls: []nativetest.ToolCall{{ID: "c2", Name: "bash", Arguments: `{"command":"wc -l < notes/todo.txt"}`}}}
		case 3:
			return nativetest.Reply{Content: "Wrote notes/todo.txt with one line.\nNEEDS_INPUT: Should I add eggs too?"}
		case 4:
			return nativetest.Reply{ToolCalls: []nativetest.ToolCall{{ID: "c3", Name: "edit",
				Arguments: `{"path":"notes/todo.txt","old":"buy milk\n","new":"buy milk\nbuy eggs\n"}`}}}
		}
		return nativetest.Reply{Content: "Added eggs."}
	}
	task, err := f.m.Delegate(context.Background(), eveMeta, tasks.DelegateRequest{Task: "Write a todo note.", Allowed: []string{"general"}})
	if err != nil {
		t.Fatal(err)
	}
	ended := f.waitEnd(t, task.ID)
	if ended.Status != transcript.TaskNeedsInput || ended.Result != "Wrote notes/todo.txt with one line.\n\nQuestion: Should I add eggs too?" {
		t.Fatalf("task %+v", ended)
	}
	reqs := f.srv.Requests()
	if len(reqs) != 3 {
		t.Fatalf("%d model calls, want 3", len(reqs))
	}
	first := reqs[0]
	sys := first.Messages[0].Content
	if !strings.HasPrefix(sys, "You are a careful helper.\n\nWork in the current directory.\n\n"+headless) || sys != reqs[2].Messages[0].Content {
		t.Fatalf("system message %q", sys)
	}
	if !slices.Equal(first.Tools, tools.CommandTools) {
		t.Fatalf("tools offered %v, want the workspace tools only", first.Tools)
	}
	if u := first.Messages[1]; u.Role != "user" || u.Content != "Write a todo note.\n\nRequested by Alex in a chat with Eve." {
		t.Fatalf("input %+v", u)
	}
	if res := reqs[2].Messages[len(reqs[2].Messages)-1]; res.Role != "tool" || res.ToolCallID != "c2" || res.Content != "exit code: 0\nstdout:\n       1" {
		t.Fatalf("bash result %+v", res)
	}

	follow, err := f.m.Delegate(context.Background(), eveMeta, tasks.DelegateRequest{Task: "Yes, add eggs.", Session: ended.SessionID, Allowed: []string{"general"}})
	if err != nil {
		t.Fatal(err)
	}
	if follow.SessionID != ended.SessionID {
		t.Fatalf("follow-up session %q, want %q", follow.SessionID, ended.SessionID)
	}
	if done := f.waitEnd(t, follow.ID); done.Status != transcript.TaskCompleted || done.Result != "Added eggs." {
		t.Fatalf("follow-up %+v", done)
	}
	got, err := os.ReadFile(filepath.Join(f.dir, "notes", "todo.txt"))
	if err != nil || string(got) != "buy milk\nbuy eggs\n" {
		t.Fatalf("file %q %v", got, err)
	}
	// The follow-up's first call carries the whole first run: the task, both
	// tool calls with their results, and the report.
	var roles []string
	for _, m := range f.srv.Requests()[3].Messages {
		roles = append(roles, m.Role)
	}
	want := []string{"system", "user", "assistant", "tool", "assistant", "tool", "assistant", "user"}
	if !slices.Equal(roles, want) {
		t.Fatalf("follow-up history %v, want %v", roles, want)
	}
}

// A workspace tool's error reaches the model as {"error": …} and the run
// goes on.
func TestHeadlessToolErrorGoesToTheModel(t *testing.T) {
	f := newHeadless(t, nil)
	f.srv.Handle = func(n int, r nativetest.Request) nativetest.Reply {
		if n == 1 {
			return nativetest.Reply{ToolCalls: []nativetest.ToolCall{{ID: "c1", Name: "read", Arguments: `{"path":"missing.txt"}`}}}
		}
		return nativetest.Reply{Content: "The file is missing."}
	}
	task, err := f.m.Delegate(context.Background(), eveMeta, tasks.DelegateRequest{Task: "Read missing.txt.", Allowed: []string{"general"}})
	if err != nil {
		t.Fatal(err)
	}
	if ended := f.waitEnd(t, task.ID); ended.Status != transcript.TaskCompleted {
		t.Fatalf("task %+v", ended)
	}
	res := f.srv.Requests()[1].Messages[3]
	if res.Role != "tool" || !strings.HasPrefix(res.Content, `{"error":"reading missing.txt failed`) {
		t.Fatalf("tool result %+v", res)
	}
}

// A headless task left running when roomd stopped becomes lost: the new
// process's runner does not know the old run.
func TestHeadlessTaskIsLostAfterARestart(t *testing.T) {
	store, err := transcript.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	sess, err := store.CreateSession(context.Background(), "eve", "general")
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTask(context.Background(), transcript.Task{RoomID: "!r:example.com", Bot: "eve", Agent: "general",
		Task: "long work", SessionID: sess.ID})
	if err != nil {
		t.Fatal(err)
	}
	// The previous process's runner numbered its runs from 1 too.
	old := New(Options{Client: NewClient("http://127.0.0.1:1/v1", "k", "m"), History: store})
	if err := store.SetTaskRun(context.Background(), task.ID, "native-"+old.boot+"-1"); err != nil {
		t.Fatal(err)
	}
	f := newHeadless(t, store)
	f.srv.Handle = func(int, nativetest.Request) nativetest.Reply {
		time.Sleep(50 * time.Millisecond)
		return nativetest.Reply{Content: "x"}
	}
	// A new run in the new process has a different id.
	if _, err := f.m.Delegate(context.Background(), eveMeta, tasks.DelegateRequest{Task: "other work", Allowed: []string{"general"}}); err != nil {
		t.Fatal(err)
	}
	if ended := f.waitEnd(t, task.ID); ended.Status != transcript.TaskLost {
		t.Fatalf("task %+v, want lost", ended)
	}
}

// A headless task's native.run is a child of its task span, with its llm
// and tool spans under it.
func TestHeadlessRunSpans(t *testing.T) {
	rec := tracingtest.Record(t)
	f := newHeadless(t, nil)
	f.srv.Handle = func(n int, r nativetest.Request) nativetest.Reply {
		if n == 1 {
			return nativetest.Reply{ToolCalls: []nativetest.ToolCall{{ID: "c1", Name: "bash", Arguments: `{"command":"echo hi"}`}}}
		}
		return nativetest.Reply{Content: "Said hi."}
	}
	ctx, tool := tracing.Tracer().Start(context.Background(), "tool")
	task, err := f.m.Delegate(ctx, eveMeta, tasks.DelegateRequest{Task: "Say hi.", Allowed: []string{"general"}})
	if err != nil {
		t.Fatal(err)
	}
	tool.End()
	f.waitEnd(t, task.ID)

	taskSpan := tracingtest.WaitNamed(t, rec, "task", 1)[0]
	run := tracingtest.WaitNamed(t, rec, "native.run", 1)[0]
	if run.Parent().SpanID() != taskSpan.SpanContext().SpanID() {
		t.Fatal("native.run is not a child of the task span")
	}
	children := append(tracingtest.Named(rec, "llm"), tracingtest.Named(rec, "tool")...)
	var llms, tls int
	for _, s := range children {
		if s.Parent().SpanID() != run.SpanContext().SpanID() {
			continue
		}
		if s.Name() == "llm" {
			llms++
		} else {
			tls++
			if tracingtest.Attr(s, tracing.ToolName) != "bash" || tracingtest.Attr(s, tracing.OutputValue) != "exit code: 0\nstdout:\nhi" {
				t.Fatalf("tool span %v", s.Attributes())
			}
		}
	}
	if llms != 2 || tls != 1 {
		t.Fatalf("%d llm and %d tool spans under native.run, want 2 and 1", llms, tls)
	}
}

// A headless native agent with ask hands part of its task to another
// headless agent and waits: the inner task is filed under the asking agent,
// one level deeper, its report is the ask tool's result, and it leaves no
// notice. A chain deeper than max_depth is refused in the tool result.
func TestHeadlessAgentAsksAnother(t *testing.T) {
	store, err := transcript.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	srv := nativetest.New(t)
	var mu sync.Mutex
	calls := map[string]int{}
	srv.Handle = func(_ int, r nativetest.Request) nativetest.Reply {
		mu.Lock()
		calls[r.Model]++
		n := calls[r.Model]
		mu.Unlock()
		if r.Model == "lookup-model" {
			return nativetest.Reply{Content: "The answer is 42."}
		}
		if n == 1 {
			return nativetest.Reply{ToolCalls: []nativetest.ToolCall{{ID: "c1", Name: "ask", Arguments: `{"task":"Find the answer."}`}}}
		}
		return nativetest.Reply{Content: "Looked it up: 42."}
	}
	ended := map[string]transcript.Task{}
	newManager := func(maxDepth int) *tasks.Manager {
		m := tasks.New(tasks.Options{Store: store, PollEvery: 5 * time.Millisecond, InlineChars: 200, MaxChars: 400, MaxDepth: maxDepth})
		general := New(Options{Client: NewClient(srv.URL, "k", "worker-model"), History: store, Persona: "You are a careful helper.",
			MaxMessages: 60, DropTo: 30, Bot: "general", MaxToolRounds: 10, Headless: true,
			DelegationTools: []string{ToolAsk}, Delegates: []AgentInfo{{Name: "lookup", Description: "Looks things up."}}, Tasks: m})
		lookup := New(Options{Client: NewClient(srv.URL, "k", "lookup-model"), History: store, Persona: "You look things up.",
			MaxMessages: 60, DropTo: 30, Bot: "lookup", Headless: true})
		m.AddWorker(tasks.Worker{Name: "general", Instructions: "Work.", Timeout: time.Minute, Runner: general})
		m.AddWorker(tasks.Worker{Name: "lookup", Instructions: "Look up.", Timeout: time.Minute, Runner: lookup})
		m.OnEnd(func(t transcript.Task) {
			mu.Lock()
			ended[t.ID] = t
			mu.Unlock()
		})
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(func() { cancel(); m.Wait() })
		if err := m.Start(ctx); err != nil {
			t.Fatal(err)
		}
		return m
	}
	waitEnded := func(id string) transcript.Task {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			mu.Lock()
			task, ok := ended[id]
			mu.Unlock()
			if ok {
				return task
			}
		}
		t.Fatalf("task %s did not end", id)
		return transcript.Task{}
	}

	m := newManager(3)
	outer, err := m.Delegate(context.Background(), eveMeta, tasks.DelegateRequest{Task: "What is the answer?", Allowed: []string{"general"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitEnded(outer.ID); got.Status != transcript.TaskCompleted || got.Result != "Looked it up: 42." {
		t.Fatalf("outer task %+v", got)
	}
	inner, err := store.GetTask(context.Background(), "t_2")
	if err != nil || inner.Bot != "general" || inner.Agent != "lookup" || inner.Mode != transcript.ModeAsk || inner.Depth != 3 ||
		inner.Status != transcript.TaskCompleted || inner.NoticedAt.IsZero() {
		t.Fatalf("inner task %+v, %v", inner, err)
	}
	mu.Lock()
	_, noticed := ended[inner.ID]
	mu.Unlock()
	if noticed {
		t.Fatal("the ask task was announced")
	}
	var lookupInput, toolResult string
	for _, r := range srv.Requests() {
		if r.Model == "lookup-model" {
			lookupInput = r.Messages[len(r.Messages)-1].Content
		} else if last := r.Messages[len(r.Messages)-1]; last.Role == "tool" {
			toolResult = last.Content
		}
	}
	if lookupInput != "Find the answer.\n\nRequested by the agent general, working on a task for Eve." {
		t.Fatalf("lookup input %q", lookupInput)
	}
	if !strings.Contains(toolResult, `"result":"The answer is 42."`) || !strings.Contains(toolResult, `"session":"s_2"`) {
		t.Fatalf("ask tool result %s", toolResult)
	}

	// With max_depth 2, general may not ask anyone.
	mu.Lock()
	calls = map[string]int{}
	mu.Unlock()
	m = newManager(2)
	outer, err = m.Delegate(context.Background(), eveMeta, tasks.DelegateRequest{Task: "Again?", Allowed: []string{"general"}})
	if err != nil {
		t.Fatal(err)
	}
	waitEnded(outer.ID)
	reqs := srv.Requests()
	if last := reqs[len(reqs)-1].Messages; !strings.Contains(last[len(last)-1].Content, "max_depth") {
		t.Fatalf("tool result at depth 3 of 2: %+v", last[len(last)-1])
	}
}
