package transcript

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Task statuses. Every status but TaskRunning is final.
const (
	TaskRunning    = "running"
	TaskCompleted  = "completed"
	TaskNeedsInput = "needs_input"
	TaskFailed     = "failed"
	TaskCancelled  = "cancelled"
	TaskLost       = "lost"
)

// Task modes: the tool that started the task.
const (
	ModeDelegate = "delegate" // the caller goes on; the outcome arrives as a notice
	ModeAsk      = "ask"      // the caller waits; the outcome is the tool result, never a notice
)

// Task is one piece of work an agent handed to another.
type Task struct {
	ID          string // t_<n>
	RoomID      string // the room of the chain's first agent
	Bot         string // the agent that asked (the caller)
	Request     string // the message that started the chain, as the first agent saw it ("" for none)
	RequestFrom string // its sender's display name
	ReplyTo     string // its event id ("" for none)
	Agent       string // the agent that works on it
	Task        string // what the caller asked the agent to do
	SessionID   string // the session it runs in (s_<n>)
	Mode        string // ModeDelegate or ModeAsk
	Depth       int    // the working agent's place in the chain (the first agent is 1)
	RunID       string // the agent's run ("" until it started)
	Status      string
	Result      string // the agent's final text, its question, or the error
	CreatedAt   time.Time
	EndedAt     time.Time // zero while running
	NoticedAt   time.Time // zero until the notice reached the caller; set at the end for a task that needs none
}

// Session is one conversation between a caller and the agent working in
// it. Every task of a session runs on the same backend session, so the
// agent keeps the earlier tasks' context.
type Session struct {
	ID         string // s_<n>
	Caller     string // the agent that opened it
	Agent      string // the agent that works in it
	BackendSID string // the id the backend keeps the history under: s_<n>-<unix time>
	CreatedAt  time.Time
	UsedAt     time.Time // the start of its newest task
}

// ErrTaskNotFound means no task has that id.
var ErrTaskNotFound = errors.New("no such task")

// ErrSessionNotFound means no session has that id.
var ErrSessionNotFound = errors.New("no such session")

// SessionBusyError means a task of the session is still running.
type SessionBusyError struct{ Session, Task string }

func (e *SessionBusyError) Error() string {
	return fmt.Sprintf("session %s has task %s still running", e.Session, e.Task)
}

const taskCols = `id, room_id, bot, request, request_from, reply_to, agent, task, session_id, mode, depth,
	run_id, status, result, created_at, ended_at, noticed_at`

// CreateSession opens a session of caller with agent and returns it.
func (s *Store) CreateSession(ctx context.Context, caller, agent string) (Session, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Session{}, err
	}
	defer tx.Rollback()
	now := time.Now().Truncate(time.Second)
	ss, err := insertSession(ctx, tx, caller, agent, "", now, now)
	if err != nil {
		return Session{}, err
	}
	return ss, tx.Commit()
}

// insertSession adds a session; backendSID "" means s_<n>-<unix time of
// createdAt>. AUTOINCREMENT never reuses a number, so a pruned session's
// id never comes back.
func insertSession(ctx context.Context, tx *sql.Tx, caller, agent, backendSID string, createdAt, usedAt time.Time) (Session, error) {
	res, err := tx.ExecContext(ctx, `INSERT INTO sessions(id, caller, agent, backend_sid, created_at, used_at) VALUES('', ?, ?, '', ?, ?)`,
		caller, agent, createdAt.Unix(), usedAt.Unix())
	if err != nil {
		return Session{}, err
	}
	n, err := res.LastInsertId()
	if err != nil {
		return Session{}, err
	}
	ss := Session{ID: fmt.Sprintf("s_%d", n), Caller: caller, Agent: agent, BackendSID: backendSID, CreatedAt: createdAt, UsedAt: usedAt}
	if ss.BackendSID == "" {
		ss.BackendSID = fmt.Sprintf("%s-%d", ss.ID, createdAt.Unix())
	}
	_, err = tx.ExecContext(ctx, `UPDATE sessions SET id = ?, backend_sid = ? WHERE n = ?`, ss.ID, ss.BackendSID, n)
	return ss, err
}

// GetSession returns one session, or ErrSessionNotFound.
func (s *Store) GetSession(ctx context.Context, id string) (Session, error) {
	var ss Session
	var created, used int64
	err := s.db.QueryRowContext(ctx, `SELECT id, caller, agent, backend_sid, created_at, used_at FROM sessions WHERE id = ?`, id).
		Scan(&ss.ID, &ss.Caller, &ss.Agent, &ss.BackendSID, &created, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, fmt.Errorf("%w: %s", ErrSessionNotFound, id)
	}
	ss.CreatedAt, ss.UsedAt = time.Unix(created, 0), time.Unix(used, 0)
	return ss, err
}

// PruneSessions deletes every session last used before before, with its
// native history, unless a task of it is still running. It returns how
// many sessions it deleted.
func (s *Store) PruneSessions(ctx context.Context, before time.Time) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	const idle = `SELECT %s FROM sessions WHERE used_at < ?1 AND id NOT IN (SELECT session_id FROM tasks WHERE status = ?2)`
	if _, err := tx.ExecContext(ctx, `DELETE FROM native_messages WHERE session_id IN (`+fmt.Sprintf(idle, "backend_sid")+`)`,
		before.Unix(), TaskRunning); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id IN (`+fmt.Sprintf(idle, "id")+`)`, before.Unix(), TaskRunning)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

// CreateTask stores a new running task in its session (t.SessionID) and
// returns it with its id and creation time set. It fails with a
// *SessionBusyError when a task of that session is still running, and
// marks the session used.
func (s *Store) CreateTask(ctx context.Context, t Task) (Task, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Task{}, err
	}
	defer tx.Rollback()
	var busy string
	err = tx.QueryRowContext(ctx, `SELECT id FROM tasks WHERE session_id = ? AND status = ? LIMIT 1`, t.SessionID, TaskRunning).Scan(&busy)
	if err == nil {
		return Task{}, &SessionBusyError{Session: t.SessionID, Task: busy}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Task{}, err
	}
	var n int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(n), 0) + 1 FROM tasks`).Scan(&n); err != nil {
		return Task{}, err
	}
	t.ID = fmt.Sprintf("t_%d", n)
	t.Status = TaskRunning
	if t.Mode == "" {
		t.Mode = ModeDelegate
	}
	t.CreatedAt = time.Now().Truncate(time.Second)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO tasks(n, id, room_id, bot, request, request_from, reply_to, agent, task, session_id, mode, depth, status, created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		n, t.ID, t.RoomID, t.Bot, t.Request, t.RequestFrom, t.ReplyTo, t.Agent, t.Task, t.SessionID, t.Mode, t.Depth,
		t.Status, t.CreatedAt.Unix()); err != nil {
		return Task{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET used_at = ? WHERE id = ?`, t.CreatedAt.Unix(), t.SessionID); err != nil {
		return Task{}, err
	}
	return t, tx.Commit()
}

// SetTaskRun records the run a task started.
func (s *Store) SetTaskRun(ctx context.Context, id, runID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE tasks SET run_id = ? WHERE id = ?`, runID, id)
	return err
}

// EndTask gives a running task its final status and result. It reports
// whether it did: a task that has already ended keeps its first outcome.
// noticed marks the task as needing no notice (a cancelled task, an ask
// task).
func (s *Store) EndTask(ctx context.Context, id, status, result string, noticed bool) (bool, error) {
	now := time.Now().Unix()
	var noticedAt int64
	if noticed {
		noticedAt = now
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE tasks SET status = ?, result = ?, ended_at = ?, noticed_at = ?
		WHERE id = ? AND status = ?`, status, result, now, noticedAt, id, TaskRunning)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// GetTask returns one task, or ErrTaskNotFound.
func (s *Store) GetTask(ctx context.Context, id string) (Task, error) {
	ts, err := s.tasks(ctx, `WHERE id = ?`, id)
	if err != nil {
		return Task{}, err
	}
	if len(ts) == 0 {
		return Task{}, fmt.Errorf("%w: %s", ErrTaskNotFound, id)
	}
	return ts[0], nil
}

// RunningTasks returns every running task, oldest first; with roomID set,
// only that room's.
func (s *Store) RunningTasks(ctx context.Context, roomID string) ([]Task, error) {
	if roomID == "" {
		return s.tasks(ctx, `WHERE status = ? ORDER BY n`, TaskRunning)
	}
	return s.tasks(ctx, `WHERE status = ? AND room_id = ? ORDER BY n`, TaskRunning, roomID)
}

// CountRunningTasks counts one caller's running tasks, in every room.
func (s *Store) CountRunningTasks(ctx context.Context, bot string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE status = ? AND bot = ?`, TaskRunning, bot).Scan(&n)
	return n, err
}

// UnnoticedTasks returns the ended tasks whose notice has not reached their
// caller yet, oldest first; with roomID and bot set, only those.
func (s *Store) UnnoticedTasks(ctx context.Context, roomID, bot string) ([]Task, error) {
	if roomID == "" {
		return s.tasks(ctx, `WHERE status != ? AND noticed_at = 0 ORDER BY n`, TaskRunning)
	}
	return s.tasks(ctx, `WHERE status != ? AND noticed_at = 0 AND room_id = ? AND bot = ? ORDER BY n`, TaskRunning, roomID, bot)
}

// MarkNoticed records that the notices of these tasks reached their caller.
func (s *Store) MarkNoticed(ctx context.Context, ids []string) error {
	now := time.Now().Unix()
	for _, id := range ids {
		if _, err := s.db.ExecContext(ctx, `UPDATE tasks SET noticed_at = ? WHERE id = ? AND noticed_at = 0`, now, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) tasks(ctx context.Context, where string, args ...any) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+taskCols+` FROM tasks `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		var t Task
		var created, ended, noticed int64
		if err := rows.Scan(&t.ID, &t.RoomID, &t.Bot, &t.Request, &t.RequestFrom, &t.ReplyTo, &t.Agent, &t.Task,
			&t.SessionID, &t.Mode, &t.Depth, &t.RunID, &t.Status, &t.Result, &created, &ended, &noticed); err != nil {
			return nil, err
		}
		t.CreatedAt = time.Unix(created, 0)
		t.EndedAt, t.NoticedAt = unixOrZero(ended), unixOrZero(noticed)
		out = append(out, t)
	}
	return out, rows.Err()
}

func unixOrZero(s int64) time.Time {
	if s == 0 {
		return time.Time{}
	}
	return time.Unix(s, 0)
}

// migrateTasks brings a tasks table from before sessions (worker,
// worker_sid, follow_up_of) to the current shape, in one transaction. Each
// distinct worker_sid becomes a session of the task's bot with its worker,
// keeping worker_sid as the session's backend_sid, so a follow-up still
// reaches the same history; sessions are numbered in the order of their
// first task. Every task keeps its id, status, result and notice state,
// with mode delegate and depth 2 (a seated agent and its worker). A table
// already in the current shape is left as it is.
func migrateTasks(ctx context.Context, db *sql.DB) error {
	var old int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('tasks') WHERE name = 'worker_sid'`).Scan(&old); err != nil {
		return err
	}
	if old == 0 {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	type oldSession struct {
		sid, bot, worker string
		first, last      int64
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT worker_sid, bot, worker, MIN(created_at), MAX(created_at) FROM tasks
		GROUP BY worker_sid ORDER BY MIN(n)`)
	if err != nil {
		return err
	}
	var olds []oldSession
	for rows.Next() {
		var o oldSession
		if err := rows.Scan(&o.sid, &o.bot, &o.worker, &o.first, &o.last); err != nil {
			rows.Close()
			return err
		}
		olds = append(olds, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, o := range olds {
		if _, err := insertSession(ctx, tx, o.bot, o.worker, o.sid, time.Unix(o.first, 0), time.Unix(o.last, 0)); err != nil {
			return err
		}
	}
	for _, stmt := range []string{
		`DROP INDEX IF EXISTS tasks_status`,
		`ALTER TABLE tasks RENAME TO tasks_old`,
		tasksTable,
		`INSERT INTO tasks(n, id, room_id, bot, request, request_from, reply_to, agent, task, session_id, mode, depth,
			run_id, status, result, created_at, ended_at, noticed_at)
		 SELECT o.n, o.id, o.room_id, o.bot, o.request, o.request_from, o.reply_to, o.worker, o.task, s.id, 'delegate', 2,
			o.run_id, o.status, o.result, o.created_at, o.ended_at, o.noticed_at
		 FROM tasks_old o JOIN sessions s ON s.backend_sid = o.worker_sid ORDER BY o.n`,
		`DROP TABLE tasks_old`,
		`CREATE INDEX IF NOT EXISTS tasks_status ON tasks(status)`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return tx.Commit()
}
