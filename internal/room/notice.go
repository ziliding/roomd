package room

import (
	"context"
	"strings"

	"github.com/ziliding/hermes-roomd/internal/contextbuild"
	"github.com/ziliding/hermes-roomd/internal/matrixio"
	"github.com/ziliding/hermes-roomd/internal/tasks"
	"github.com/ziliding/hermes-roomd/internal/transcript"
)

// Tasks is the orchestrator's view of delegated tasks (tasks.Manager
// implements it). Notices returns the rendered notices of the bot's ended
// tasks in a room that have not reached it, and those tasks; Delivered is
// called with their ids only after a run that carried them succeeded, so a
// failed run offers them again.
type Tasks interface {
	Notices(ctx context.Context, roomID, bot string) (string, []transcript.Task)
	Delivered(ctx context.Context, ids []string)
	Running(ctx context.Context, roomID string) []transcript.Task
}

// noticeReq is a notice item: a task of this bot ended.
type noticeReq struct {
	bot      string
	deferred bool // already moved behind a user message once
}

// TaskEnded queues a notice item in the task's room. It never blocks: with
// the inbox full, the notice waits for the bot's next turn.
func (o *Orchestrator) TaskEnded(t transcript.Task) {
	w, ok := o.rooms[t.RoomID]
	if !ok {
		o.log.Warn("task ended in a room roomd no longer runs; its notice is not delivered", "task", t.ID, "room", t.RoomID)
		return
	}
	o.queueNotice(w, t.Bot)
}

func (o *Orchestrator) queueNotice(w *worker, bot string) {
	if o.tasks == nil {
		return
	}
	select {
	case w.inbox <- queued{notice: &noticeReq{bot: bot}, epoch: w.userEpoch.Load()}:
	default:
		o.log.Warn("room inbox full; a task notice waits for the bot's next turn", "room", w.id, "bot", bot)
	}
}

// noticeInstruction asks the bot to report on its ended tasks.
func noticeInstruction(user string) string {
	return "A task you handed to a helper has ended; its notice is above. Tell " + user +
		" how it went, in your own words."
}

// runNotice gives a bot a turn of its own to report its ended tasks, unless
// a turn of the bot already delivered their notices. A user message queued
// since the task ended goes first: the item moves behind it, once. The
// reply is posted as a reply to the message that asked for the newest
// task. It is not an owed reply and is not counted against max_bot_turns;
// the others may react to it as bot-to-bot continuation.
func (o *Orchestrator) runNotice(ctx context.Context, w *worker, q queued) {
	bot := q.notice.bot
	log := o.log.With("room", w.id, "bot", bot)
	if _, ok := w.bots[bot]; !ok || o.tasks == nil {
		return
	}
	if q.epoch != w.userEpoch.Load() && !q.notice.deferred {
		q.notice.deferred = true
		q.epoch = w.userEpoch.Load()
		select {
		case w.inbox <- q:
			log.Debug("notice turn moved behind the user's message")
			return
		default: // inbox full: report now
		}
	}
	_, pending := o.tasks.Notices(ctx, w.id, bot)
	if len(pending) == 0 {
		log.Debug("task notices already delivered; no notice turn")
		return
	}
	if w.jobFor(bot) != nil {
		log.Info("bot is busy; its task notices wait for it")
		return
	}
	replyTo := ""
	for _, t := range pending {
		if t.ReplyTo != "" {
			replyTo = t.ReplyTo
		}
	}
	epoch := w.userEpoch.Load()
	log.Info("notice turn: reporting ended tasks", "tasks", len(pending))
	text, out := o.speakReplying(ctx, w, bot, triggerNotice, noticeInstruction(w.roster.User().Display), matrixio.Message{}, replyTo)
	if out != spoke {
		return
	}
	w.state.BotSpoke(bot, false)
	trig := o.botTrigger(w, bot, text, false)
	if t, ok := o.results(ctx, w); ok {
		trig = t
	}
	st := w.state
	st.Busy = w.busyBots()
	plan, ok := o.decide(ctx, w, epoch, st, trig)
	if !ok {
		return
	}
	o.turns(ctx, w, epoch, matrixio.Message{}, plan, nil)
}

// runMeta describes a run to the backend: the room, the bot and the message
// that started the chain (none for check-ins and notice turns).
func (o *Orchestrator) runMeta(w *worker, botKey string, req matrixio.Message) tasks.RunMeta {
	m := tasks.RunMeta{RoomID: w.id, BotKey: botKey, BotName: display(w, botKey), UserName: w.roster.User().Display, ReplyTo: req.EventID}
	if req.EventID != "" {
		e := entryOf(req)
		m.Request = w.builder.Rewrite(e.Body, e.FormattedBody)
		m.RequestFrom = w.roster.DisplayFor(req.Sender)
	}
	return m
}

// taskStatus tells bot self about the tasks running in the room: its own,
// so it does not delegate them twice, and the others', so it does not take
// on their work.
func (o *Orchestrator) taskStatus(ctx context.Context, w *worker, self string) string {
	if o.tasks == nil {
		return ""
	}
	var lines []string
	for _, t := range o.tasks.Running(ctx, w.id) {
		what := quote(t.Task)
		if t.Bot == self {
			line := "You have a task running: " + t.ID + " (" + t.Worker + ")"
			if t.RequestFrom != "" {
				line += ", for " + t.RequestFrom
			}
			lines = append(lines, line+": "+what+". You are told when it ends.")
			continue
		}
		if _, ok := w.bots[t.Bot]; !ok {
			continue
		}
		name := display(w, t.Bot)
		line := name + " has a task running"
		if t.RequestFrom != "" {
			line += " for " + t.RequestFrom
		}
		lines = append(lines, line+": "+what+". Its outcome goes to "+name+"; don't do that task yourself.")
	}
	return strings.Join(lines, "\n")
}

// quote renders task text for a status line: one line, escaped, shortened.
func quote(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if r := []rune(text); len(r) > maxRequestQuote {
		text = strings.TrimSpace(string(r[:maxRequestQuote])) + "…"
	}
	return `"` + contextbuild.Escape(text) + `"`
}

func joinLines(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "\n")
}
