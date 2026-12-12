package transcript

import (
	"context"
	"time"
)

// NativeMessage is one stored message of a native bot's session: Role is
// user or assistant, Body the message as JSON, exactly as it is sent to the
// model.
type NativeMessage struct {
	Role string
	Body string
}

// NativeHistory returns a session's stored messages, oldest first.
func (s *Store) NativeHistory(ctx context.Context, sessionID string) ([]NativeMessage, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT role, body FROM native_messages WHERE session_id = ? ORDER BY seq`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NativeMessage
	for rows.Next() {
		var m NativeMessage
		if err := rows.Scan(&m.Role, &m.Body); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// AppendNative adds one completed run's messages to a session, in order,
// in one transaction. When the session then holds maxMessages or more, the
// oldest are dropped so that at most dropTo remain, cut where a user
// message starts; with no user message among the newest dropTo, the cut is
// at the last user message. Dropping many at once, rarely, keeps the
// prompt prefix the same between drops, so the endpoint's cache stays
// warm.
func (s *Store) AppendNative(ctx context.Context, sessionID string, msgs []NativeMessage, maxMessages, dropTo int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var last int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq), 0) FROM native_messages WHERE session_id = ?`, sessionID).Scan(&last); err != nil {
		return err
	}
	now := time.Now().Unix()
	for i, m := range msgs {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO native_messages(session_id, seq, role, body, created_at) VALUES(?,?,?,?,?)`,
			sessionID, last+int64(i)+1, m.Role, m.Body, now); err != nil {
			return err
		}
	}
	var n int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM native_messages WHERE session_id = ?`, sessionID).Scan(&n); err != nil {
		return err
	}
	if n >= maxMessages {
		// The oldest user message among the newest dropTo, else the newest
		// user message of all.
		var cut int64
		err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(
			  (SELECT MIN(seq) FROM (SELECT seq, role FROM native_messages WHERE session_id = ?1 ORDER BY seq DESC LIMIT ?2) WHERE role = 'user'),
			  (SELECT MAX(seq) FROM native_messages WHERE session_id = ?1 AND role = 'user'),
			  0)`, sessionID, dropTo).Scan(&cut)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM native_messages WHERE session_id = ? AND seq < ?`, sessionID, cut); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// PruneNative deletes every native session whose newest message is older
// than before, and returns how many messages it deleted.
func (s *Store) PruneNative(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM native_messages WHERE session_id IN (
		  SELECT session_id FROM native_messages GROUP BY session_id HAVING MAX(created_at) < ?)`, before.Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
