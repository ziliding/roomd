package transcript

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"
)

// oldTasksTable is the tasks table from before sessions.
const oldTasksTable = `CREATE TABLE tasks (
	n            INTEGER PRIMARY KEY AUTOINCREMENT,
	id           TEXT NOT NULL UNIQUE,
	room_id      TEXT NOT NULL,
	bot          TEXT NOT NULL,
	request      TEXT NOT NULL,
	request_from TEXT NOT NULL,
	reply_to     TEXT NOT NULL,
	worker       TEXT NOT NULL,
	task         TEXT NOT NULL,
	follow_up_of TEXT NOT NULL DEFAULT '',
	worker_sid   TEXT NOT NULL,
	run_id       TEXT NOT NULL DEFAULT '',
	status       TEXT NOT NULL,
	result       TEXT NOT NULL DEFAULT '',
	created_at   INTEGER NOT NULL,
	ended_at     INTEGER NOT NULL DEFAULT 0,
	noticed_at   INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX tasks_status ON tasks(status);`

// The migration carries every old task over: each worker_sid becomes a
// session of the task's bot with its worker, keeping worker_sid as the
// backend id; statuses, results and pending notices stay as they were.
func TestMigrationCarriesAnOldTasksTableOver(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/old.db"
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(oldTasksTable + `
		INSERT INTO tasks(n, id, room_id, bot, request, request_from, reply_to, worker, task, follow_up_of, worker_sid, run_id, status, result, created_at, ended_at, noticed_at) VALUES
		(1, 't_1', '!r:z', 'eve', 'deploy it', 'Alex', '$a', 'coder', 'Deploy.', '', 'task-t_1-100', 'run_1', 'needs_input', 'Which branch?', 100, 110, 120),
		(2, 't_2', '!r:z', 'ada', '', '', '', 'general', 'Check disk.', '', 'task-t_2-200', 'run_2', 'running', '', 200, 0, 0),
		(3, 't_3', '!r:z', 'eve', 'deploy it', 'Alex', '$b', 'coder', 'Main.', 't_1', 'task-t_1-100', 'run_3', 'completed', 'Done on main.', 300, 310, 0)`); err != nil {
		t.Fatal(err)
	}
	old.Close()

	for i := range 2 { // opening twice: the second open finds the current shape
		s, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		t1, err1 := s.GetTask(ctx, "t_1")
		t2, err2 := s.GetTask(ctx, "t_2")
		t3, err3 := s.GetTask(ctx, "t_3")
		if err := errors.Join(err1, err2, err3); err != nil {
			t.Fatal(err)
		}
		if t1.SessionID != "s_1" || t3.SessionID != "s_1" || t2.SessionID != "s_2" {
			t.Fatalf("sessions %s %s %s, want s_1 s_2 s_1", t1.SessionID, t2.SessionID, t3.SessionID)
		}
		if t1.Agent != "coder" || t1.Status != TaskNeedsInput || t1.Result != "Which branch?" || t1.NoticedAt.Unix() != 120 ||
			t1.Mode != ModeDelegate || t1.Depth != 2 || t1.RunID != "run_1" || t1.ReplyTo != "$a" || t1.Request != "deploy it" {
			t.Fatalf("t_1 %+v", t1)
		}
		s1, err := s.GetSession(ctx, "s_1")
		if err != nil || s1.Caller != "eve" || s1.Agent != "coder" || s1.BackendSID != "task-t_1-100" ||
			s1.CreatedAt.Unix() != 100 || s1.UsedAt.Unix() != 300 {
			t.Fatalf("s_1 %+v, %v", s1, err)
		}
		if s2, _ := s.GetSession(ctx, "s_2"); s2.Caller != "ada" || s2.Agent != "general" || s2.BackendSID != "task-t_2-200" {
			t.Fatalf("s_2 %+v", s2)
		}
		if running, _ := s.RunningTasks(ctx, ""); len(running) != 1+i || running[0].ID != "t_2" {
			t.Fatalf("running %+v", running)
		}
		if pending, _ := s.UnnoticedTasks(ctx, "!r:z", "eve"); len(pending) != 1 || pending[0].ID != "t_3" {
			t.Fatalf("pending notices %+v", pending)
		}
		if i == 0 {
			// New tasks and sessions continue the numbering.
			ss, err := s.CreateSession(ctx, "eve", "general")
			if err != nil || ss.ID != "s_3" || !strings.HasPrefix(ss.BackendSID, "s_3-") {
				t.Fatalf("new session %+v, %v", ss, err)
			}
			nt, err := s.CreateTask(ctx, Task{RoomID: "!r:z", Bot: "eve", Agent: "general", Task: "x", SessionID: ss.ID, Depth: 2})
			if err != nil || nt.ID != "t_4" {
				t.Fatalf("new task %+v, %v", nt, err)
			}
		}
		s.Close()
	}
}

func TestSessionsRefuseASecondRunningTaskAndArePruned(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	idle, _ := s.CreateSession(ctx, "eve", "general")
	busy, _ := s.CreateSession(ctx, "eve", "general")
	if err := s.AppendNative(ctx, idle.BackendSID, []NativeMessage{{Role: "user", Body: `{}`}}, 60, 30); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTask(ctx, Task{Bot: "eve", Agent: "general", Task: "a", SessionID: busy.ID}); err != nil {
		t.Fatal(err)
	}
	var be *SessionBusyError
	if _, err := s.CreateTask(ctx, Task{Bot: "eve", Agent: "general", Task: "b", SessionID: busy.ID}); !errors.As(err, &be) || be.Task != "t_1" {
		t.Fatalf("second task in a busy session: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE sessions SET used_at = ?`, time.Now().Add(-31*24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	n, err := s.PruneSessions(ctx, time.Now().Add(-30*24*time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("pruned %d, %v; want the idle session only (the other has a running task)", n, err)
	}
	if _, err := s.GetSession(ctx, idle.ID); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("idle session after pruning: %v", err)
	}
	if h, _ := s.NativeHistory(ctx, idle.BackendSID); len(h) != 0 {
		t.Fatalf("idle session's history kept: %v", h)
	}
	if _, err := s.GetSession(ctx, busy.ID); err != nil {
		t.Fatalf("busy session pruned: %v", err)
	}
	// A pruned session's number never comes back.
	if ss, _ := s.CreateSession(ctx, "eve", "general"); ss.ID != "s_3" {
		t.Fatalf("new session %s, want s_3", ss.ID)
	}
}
