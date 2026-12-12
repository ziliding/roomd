package transcript

import (
	"context"
	"errors"
	"fmt"
	"strings"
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

// Task is one piece of work a native bot handed to a worker.
type Task struct {
	ID          string // t_<n>
	RoomID      string
	Bot         string
	Request     string // the message that started the chain, as the bot saw it ("" for none)
	RequestFrom string // its sender's display name
	ReplyTo     string // its event id ("" for none)
	Worker      string
	Task        string // what the bot asked the worker to do
	FollowUpOf  string // the task this continues ("" for none)
	WorkerSID   string // the worker's session id
	RunID       string // the worker's run ("" until it started)
	Status      string
	Result      string // the worker's final text, its question, or the error
	CreatedAt   time.Time
	EndedAt     time.Time // zero while running
	NoticedAt   time.Time // zero until the notice reached the bot
}

// ErrTaskNotFound means no task has that id.
var ErrTaskNotFound = errors.New("no such task")

const taskCols = `id, room_id, bot, request, request_from, reply_to, worker, task, follow_up_of,
	worker_sid, run_id, status, result, created_at, ended_at, noticed_at`

// CreateTask stores a new running task and returns it with its id and
// creation time set. WorkerSID may contain "{id}", which is replaced by the
// new id.
func (s *Store) CreateTask(ctx context.Context, t Task) (Task, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Task{}, err
	}
	defer tx.Rollback()
	var n int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(n), 0) + 1 FROM tasks`).Scan(&n); err != nil {
		return Task{}, err
	}
	t.ID = fmt.Sprintf("t_%d", n)
	t.WorkerSID = strings.ReplaceAll(t.WorkerSID, "{id}", t.ID)
	t.Status = TaskRunning
	t.CreatedAt = time.Now().Truncate(time.Second)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO tasks(n, id, room_id, bot, request, request_from, reply_to, worker, task, follow_up_of, worker_sid, status, created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		n, t.ID, t.RoomID, t.Bot, t.Request, t.RequestFrom, t.ReplyTo, t.Worker, t.Task, t.FollowUpOf, t.WorkerSID,
		t.Status, t.CreatedAt.Unix()); err != nil {
		return Task{}, err
	}
	return t, tx.Commit()
}

// SetTaskRun records the worker run a task started.
func (s *Store) SetTaskRun(ctx context.Context, id, runID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE tasks SET run_id = ? WHERE id = ?`, runID, id)
	return err
}

// EndTask gives a running task its final status and result. It reports
// whether it did: a task that has already ended keeps its first outcome.
// noticed marks the task as needing no notice (a cancelled task).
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

// CountRunningTasks counts one bot's running tasks, in every room.
func (s *Store) CountRunningTasks(ctx context.Context, bot string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE status = ? AND bot = ?`, TaskRunning, bot).Scan(&n)
	return n, err
}

// UnnoticedTasks returns the ended tasks whose notice has not reached their
// bot yet, oldest first; with roomID and bot set, only those.
func (s *Store) UnnoticedTasks(ctx context.Context, roomID, bot string) ([]Task, error) {
	if roomID == "" {
		return s.tasks(ctx, `WHERE status != ? AND noticed_at = 0 ORDER BY n`, TaskRunning)
	}
	return s.tasks(ctx, `WHERE status != ? AND noticed_at = 0 AND room_id = ? AND bot = ? ORDER BY n`, TaskRunning, roomID, bot)
}

// MarkNoticed records that the notices of these tasks reached their bot.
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
		if err := rows.Scan(&t.ID, &t.RoomID, &t.Bot, &t.Request, &t.RequestFrom, &t.ReplyTo, &t.Worker, &t.Task,
			&t.FollowUpOf, &t.WorkerSID, &t.RunID, &t.Status, &t.Result, &created, &ended, &noticed); err != nil {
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
