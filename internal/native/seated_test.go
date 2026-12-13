package native

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ziliding/hermes-roomd/internal/agent"
	"github.com/ziliding/hermes-roomd/internal/native/nativetest"
	"github.com/ziliding/hermes-roomd/internal/tasks"
	"github.com/ziliding/hermes-roomd/internal/transcript"
)

// A task delegated to a seated agent runs on its task runner: the system
// message is its persona, its instructions_file and the task block with the
// seated part; the run sees nothing of its room session, and its room
// session gains nothing from it. Its own ask is filed under it, names it by
// its display name, and leaves no notice; the delegate task's notice goes
// to the agent that delegated. With max_depth 2 the seated agent may not
// ask further.
func TestSeatedAgentRunsADelegatedTask(t *testing.T) {
	ctx := context.Background()
	store, err := transcript.Open(ctx, ":memory:")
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
		switch r.Model {
		case "ada-room":
			return nativetest.Reply{Content: "The roses are blooming."}
		case "lookup-model":
			return nativetest.Reply{Content: "Frost is due on Friday."}
		}
		if n == 1 {
			return nativetest.Reply{ToolCalls: []nativetest.ToolCall{{ID: "c1", Name: "ask", Arguments: `{"task":"When is the first frost?"}`}}}
		}
		return nativetest.Reply{Content: "Cover the roses before Friday's frost."}
	}
	const persona = "You are Ada, a gardener."

	// Ada's room self has a conversation of its own first.
	room := New(Options{Client: NewClient(srv.URL, "k", "ada-room"), History: store, Persona: persona,
		MaxMessages: 60, DropTo: 30, Bot: "ada"})
	id, err := room.Start(ctx, "room-ada", "Room rules.", "How is the garden?")
	if err != nil {
		t.Fatal(err)
	}
	waitRun(t, room, id)
	roomBefore, err := store.NativeHistory(ctx, "room-ada")
	if err != nil || len(roomBefore) != 2 {
		t.Fatalf("room history %d messages, %v", len(roomBefore), err)
	}

	ended := map[string]transcript.Task{}
	newManager := func(maxDepth int) *tasks.Manager {
		m := tasks.New(tasks.Options{Store: store, PollEvery: 5 * time.Millisecond, InlineChars: 200, MaxChars: 400, MaxDepth: maxDepth})
		task := New(Options{Client: NewClient(srv.URL, "k", "ada-task"), History: store, Persona: persona,
			MaxMessages: 60, DropTo: 30, Bot: "ada", MaxToolRounds: 4, SeatedTask: true,
			DelegationTools: []string{ToolAsk}, Delegates: []AgentInfo{{Name: "lookup", Description: "Looks things up."}}, Tasks: m})
		lookup := New(Options{Client: NewClient(srv.URL, "k", "lookup-model"), History: store, Persona: "You look things up.",
			MaxMessages: 60, DropTo: 30, Bot: "lookup", Headless: true})
		m.AddWorker(tasks.Worker{Name: "ada", Display: "Ada", Instructions: "Answer garden questions.", Timeout: time.Minute, Runner: task})
		m.AddWorker(tasks.Worker{Name: "lookup", Instructions: "Look up.", Timeout: time.Minute, Runner: lookup})
		m.OnEnd(func(t transcript.Task) {
			mu.Lock()
			ended[t.ID] = t
			mu.Unlock()
		})
		c, cancel := context.WithCancel(ctx)
		t.Cleanup(func() { cancel(); m.Wait() })
		if err := m.Start(c); err != nil {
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
	outer, err := m.Delegate(ctx, eveMeta, tasks.DelegateRequest{Task: "Should I cover the roses?", Allowed: []string{"ada"}})
	if err != nil {
		t.Fatal(err)
	}
	got := waitEnded(outer.ID)
	if got.Status != transcript.TaskCompleted || got.Result != "Cover the roses before Friday's frost." || got.Bot != "eve" {
		t.Fatalf("outer task %+v", got)
	}

	var taskReqs []nativetest.Request
	var lookupInput string
	for _, r := range srv.Requests() {
		switch r.Model {
		case "ada-task":
			taskReqs = append(taskReqs, r)
		case "lookup-model":
			lookupInput = r.Messages[len(r.Messages)-1].Content
		}
	}
	if len(taskReqs) != 2 {
		t.Fatalf("%d task model calls, want 2", len(taskReqs))
	}
	first := taskReqs[0].Messages
	if want := persona + "\n\nAnswer garden questions.\n\n" + headless + "\n\n" + seatedTask; first[0].Content != want {
		t.Fatalf("task system message %q", first[0].Content)
	}
	if len(first) != 2 || first[1].Content != "Should I cover the roses?\n\nRequested by Alex in a chat with Eve." {
		t.Fatalf("task run messages %+v: it sees more than the task", first)
	}
	if lookupInput != "When is the first frost?\n\nRequested by the agent Ada, working on a task for Eve." {
		t.Fatalf("lookup input %q", lookupInput)
	}
	inner, err := store.GetTask(ctx, "t_2")
	if err != nil || inner.Bot != "ada" || inner.Agent != "lookup" || inner.Mode != transcript.ModeAsk || inner.Depth != 3 || inner.NoticedAt.IsZero() {
		t.Fatalf("inner task %+v, %v", inner, err)
	}
	if pending, err := store.UnnoticedTasks(ctx, eveMeta.RoomID, "ada"); err != nil || len(pending) != 0 {
		t.Fatalf("notices for ada %+v, %v", pending, err)
	}
	roomAfter, err := store.NativeHistory(ctx, "room-ada")
	if err != nil || len(roomAfter) != len(roomBefore) {
		t.Fatalf("room history %d messages after the task, want %d (%v)", len(roomAfter), len(roomBefore), err)
	}
	for _, msg := range roomAfter {
		if strings.Contains(msg.Body, "roses?") || strings.Contains(msg.Body, "frost") {
			t.Fatalf("the room session holds task work: %s", msg.Body)
		}
	}

	// With max_depth 2, Ada working on Eve's task may not ask anyone.
	mu.Lock()
	calls = map[string]int{}
	mu.Unlock()
	m = newManager(2)
	outer, err = m.Delegate(ctx, eveMeta, tasks.DelegateRequest{Task: "Again?", Allowed: []string{"ada"}})
	if err != nil {
		t.Fatal(err)
	}
	waitEnded(outer.ID)
	reqs := srv.Requests()
	if last := reqs[len(reqs)-1].Messages; !strings.Contains(last[len(last)-1].Content, "max_depth") {
		t.Fatalf("tool result at depth 3 of 2: %+v", last[len(last)-1])
	}
}

// waitRun waits for a run to end and fails unless it completed.
func waitRun(t *testing.T, r *Runner, id string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		st, err := r.Status(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if st.Status == StatusRunning {
			continue
		}
		if st.Status != agent.StatusCompleted {
			t.Fatalf("run %+v", st)
		}
		return
	}
	t.Fatalf("run %s did not end", id)
}
