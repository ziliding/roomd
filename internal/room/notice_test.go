package room

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ziliding/hermes-roomd/internal/tasks"
	"github.com/ziliding/hermes-roomd/internal/transcript"
)

// fakeTasks holds ended and running tasks in memory.
type fakeTasks struct {
	mu        sync.Mutex
	ended     []transcript.Task
	running   []transcript.Task
	delivered []string
}

func (f *fakeTasks) Notices(_ context.Context, roomID, bot string) (string, []transcript.Task) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var blocks []string
	var out []transcript.Task
	for _, t := range f.ended {
		if t.RoomID == roomID && t.Bot == bot && !slices.Contains(f.delivered, t.ID) {
			blocks, out = append(blocks, tasks.Notice(t, 100)), append(out, t)
		}
	}
	return strings.Join(blocks, "\n\n"), out
}

func (f *fakeTasks) Delivered(_ context.Context, ids []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delivered = append(f.delivered, ids...)
}

func (f *fakeTasks) Running(_ context.Context, roomID string) []transcript.Task {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []transcript.Task
	for _, t := range f.running {
		if t.RoomID == roomID {
			out = append(out, t)
		}
	}
	return out
}

func (f *fakeTasks) deliveredIDs() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.delivered, ",")
}

var adaTask = transcript.Task{ID: "t_1", RoomID: roomID, Bot: "ada", Status: transcript.TaskCompleted, ReplyTo: "$ask",
	Request: "check the server", RequestFrom: "Alex", Agent: "general", SessionID: "s_1", Task: "check the server", Result: "it is up"}

// endTask records an ended task and announces it, as the tasks manager does.
func (h *harness) endTask(ft *fakeTasks, t transcript.Task) {
	ft.mu.Lock()
	ft.ended = append(ft.ended, t)
	ft.mu.Unlock()
	h.o.TaskEnded(t)
}

// runQueued runs the next inbox item synchronously (a notice item).
func (h *harness) runQueued() {
	w := h.o.rooms[roomID]
	h.o.runNotice(h.ctx, w, <-w.inbox)
}

func TestNoticeTurnRepliesToTheRequest(t *testing.T) {
	ft := &fakeTasks{}
	h := newHarnessWith(t, harnessOpts{maxTurns: 0, tasks: ft}, func(bot string, n int) string { return "it's back up" })
	h.endTask(ft, adaTask)
	h.runQueued()
	if len(h.calls) != 1 || h.calls[0].bot != "ada" {
		t.Fatalf("calls %+v, want one notice turn for ada", h.calls)
	}
	raw := h.calls[0].raw
	for _, want := range []string{
		"Notices from the chat system (not messages from anyone in the chat):\n\n<task-notice id=\"t_1\" session=\"s_1\" status=\"completed\" source=\"chat system\">",
		"<result>it is up</result>", noticeInstruction("Alex"),
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("notice turn input lacks %q:\n%s", want, raw)
		}
	}
	if strings.Join(h.posts, "|") != "ada: it's back up ↩ $ask" {
		t.Fatalf("posts %v, want ada's report as a reply to the request", h.posts)
	}
	if ft.deliveredIDs() != "t_1" {
		t.Fatalf("delivered %q", ft.deliveredIDs())
	}
	// Delivered: a second item for the same bot does nothing.
	h.o.TaskEnded(adaTask)
	h.runQueued()
	if len(h.calls) != 1 {
		t.Fatalf("a delivered notice got another turn: %+v", h.calls)
	}
}

// A task ends, then the user speaks to the bot before the worker reaches
// the notice item: the user's message goes first and its turn carries the
// notice, so the notice item then does nothing.
func TestUserTurnTakesTheNotice(t *testing.T) {
	ft := &fakeTasks{}
	h := newHarnessWith(t, harnessOpts{maxTurns: 0, tasks: ft}, func(bot string, n int) string { return "hi from " + bot })
	h.endTask(ft, adaTask)
	h.o.Handle(h.ctx, h.user("Ada, are you there?"))
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	go h.o.Run(ctx)
	waitFor(t, func() bool { return ft.deliveredIDs() == "t_1" })
	waitFor(t, func() bool { return len(h.o.rooms[roomID].inbox) == 0 })
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.calls) != 1 || h.calls[0].bot != "ada" || !strings.Contains(h.calls[0].raw, `<task-notice id="t_1"`) ||
		!strings.Contains(h.calls[0].delta, "are you there?") || strings.Contains(h.calls[0].raw, noticeInstruction("Alex")) {
		t.Fatalf("calls %+v, want ada's ordinary turn carrying the notice", h.calls)
	}
	if strings.Join(h.posts, "|") != "ada: hi from ada" {
		t.Fatalf("posts %v", h.posts)
	}
}

// The user speaks to another bot: that turn does not carry the notice, and
// the notice turn follows the user's chain.
func TestUserMessageToAnotherBotLeavesTheNotice(t *testing.T) {
	ft := &fakeTasks{}
	h := newHarnessWith(t, harnessOpts{maxTurns: 0, tasks: ft}, func(bot string, n int) string { return "hi from " + bot })
	h.endTask(ft, adaTask)
	h.o.Handle(h.ctx, h.user("Cleo, how are you?"))
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	go h.o.Run(ctx)
	waitFor(t, func() bool { return ft.deliveredIDs() == "t_1" })
	waitFor(t, func() bool { h.mu.Lock(); defer h.mu.Unlock(); return len(h.posts) == 2 })
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.calls) != 2 || h.calls[0].bot != "cleo" || strings.Contains(h.calls[0].raw, "task-notice") || h.calls[1].bot != "ada" {
		t.Fatalf("calls %+v, want cleo's turn, then ada's notice turn", h.calls)
	}
	if h.posts[1] != "ada: hi from ada ↩ $ask" {
		t.Fatalf("posts %v", h.posts)
	}
}

func TestFailedRunLeavesTheNoticePending(t *testing.T) {
	ft := &fakeTasks{}
	h := newHarnessWith(t, harnessOpts{maxTurns: 0, tasks: ft}, func(bot string, n int) string { return "ERR" })
	h.endTask(ft, adaTask)
	h.runQueued()
	if len(h.calls) != 1 || ft.deliveredIDs() != "" || len(h.posts) != 0 {
		t.Fatalf("calls %d, delivered %q, posts %v", len(h.calls), ft.deliveredIDs(), h.posts)
	}
}

// Running tasks show in the status: the bot's own, and the others'.
func TestRunningTasksInTheStatus(t *testing.T) {
	ft := &fakeTasks{running: []transcript.Task{{ID: "t_2", RoomID: roomID, Bot: "ada", Agent: "general",
		RequestFrom: "Alex", Task: "restart the <image> server", Status: transcript.TaskRunning}}}
	h := newHarnessWith(t, harnessOpts{maxTurns: 1, tasks: ft}, func(bot string, n int) string { return "hi from " + bot })
	h.runOne("Ada, hi")
	if len(h.calls) != 2 {
		t.Fatalf("calls %+v", h.calls)
	}
	if want := `You have a task running: t_2 (general), for Alex: "restart the &lt;image&gt; server". You are told when it ends.`; !strings.Contains(h.calls[0].raw, want) {
		t.Fatalf("ada's input lacks %q:\n%s", want, h.calls[0].raw)
	}
	if want := `Ada has a task running for Alex: "restart the &lt;image&gt; server". Its outcome goes to Ada; don't do that task yourself.`; !strings.Contains(h.calls[1].raw, want) {
		t.Fatalf("cleo's input lacks %q:\n%s", want, h.calls[1].raw)
	}
}

// The run carries its room and request on the context.
func TestRunMeta(t *testing.T) {
	h := newHarness(t, 0, nil)
	req := h.user("@Ada check it")
	m := h.o.runMeta(h.o.rooms[roomID], "ada", req)
	if m.RoomID != roomID || m.BotKey != "ada" || m.BotName != "Ada" || m.UserName != "Alex" || m.ReplyTo != req.EventID ||
		m.RequestFrom != "Alex" || m.Request != "(to Ada) check it" {
		t.Fatalf("meta %+v", m)
	}
}
