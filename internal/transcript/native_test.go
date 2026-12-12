package transcript

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

func openNative(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// turn is one run: a user message and the reply.
func turn(i int) []NativeMessage {
	return []NativeMessage{{Role: "user", Body: fmt.Sprintf("u%d", i)}, {Role: "assistant", Body: fmt.Sprintf("a%d", i)}}
}

func bodies(t *testing.T, s *Store, sid string) []string {
	t.Helper()
	h, err := s.NativeHistory(context.Background(), sid)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range h {
		out = append(out, m.Body)
	}
	return out
}

func TestNativeHistoryKeepsOrderPerSession(t *testing.T) {
	ctx := context.Background()
	s := openNative(t)
	for i := 1; i <= 2; i++ {
		if err := s.AppendNative(ctx, "a", turn(i), 60, 30); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AppendNative(ctx, "b", turn(9), 60, 30); err != nil {
		t.Fatal(err)
	}
	if got := bodies(t, s, "a"); !slices.Equal(got, []string{"u1", "a1", "u2", "a2"}) {
		t.Fatalf("session a %v", got)
	}
	if got := bodies(t, s, "b"); !slices.Equal(got, []string{"u9", "a9"}) {
		t.Fatalf("session b %v", got)
	}
	if got := bodies(t, s, "none"); len(got) != 0 {
		t.Fatalf("unknown session %v", got)
	}
}

// Reaching max_messages drops the oldest down to at most drop_to, in one
// step, and the kept part starts with a user message.
func TestNativeHistoryDropsInOneStepAtAUserMessage(t *testing.T) {
	ctx := context.Background()
	s := openNative(t)
	for i := 1; i <= 4; i++ { // 8 messages, under the cap of 10
		if err := s.AppendNative(ctx, "a", turn(i), 10, 5); err != nil {
			t.Fatal(err)
		}
	}
	if got := bodies(t, s, "a"); len(got) != 8 {
		t.Fatalf("dropped early: %v", got)
	}
	if err := s.AppendNative(ctx, "a", turn(5), 10, 5); err != nil { // 10: drop to <= 5 at a user message
		t.Fatal(err)
	}
	if got := bodies(t, s, "a"); !slices.Equal(got, []string{"u4", "a4", "u5", "a5"}) {
		t.Fatalf("after the drop %v", got)
	}
	if err := s.AppendNative(ctx, "a", turn(6), 10, 5); err != nil { // 6: no drop
		t.Fatal(err)
	}
	if got := bodies(t, s, "a"); len(got) != 6 || got[0] != "u4" {
		t.Fatalf("dropped again too soon: %v", got)
	}
}

// With no user message among the newest drop_to, the cut is at the last
// user message, so a long run keeps its user message.
func TestNativeHistoryCutWithoutAUserMessageNearTheEnd(t *testing.T) {
	ctx := context.Background()
	s := openNative(t)
	run := []NativeMessage{{Role: "user", Body: "u1"}}
	for i := 1; i <= 5; i++ {
		run = append(run, NativeMessage{Role: "assistant", Body: fmt.Sprintf("a%d", i)})
	}
	if err := s.AppendNative(ctx, "a", turn(0), 8, 3); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendNative(ctx, "a", run, 8, 3); err != nil {
		t.Fatal(err)
	}
	if got := bodies(t, s, "a"); len(got) != 6 || got[0] != "u1" {
		t.Fatalf("history %v", got)
	}
}

func TestPruneNativeDeletesOnlyIdleSessions(t *testing.T) {
	ctx := context.Background()
	s := openNative(t)
	for _, sid := range []string{"old", "new"} {
		if err := s.AppendNative(ctx, sid, turn(1), 60, 30); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE native_messages SET created_at = ? WHERE session_id = 'old'`,
		time.Now().Add(-31*24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	n, err := s.PruneNative(ctx, time.Now().Add(-30*24*time.Hour))
	if err != nil || n != 2 {
		t.Fatalf("pruned %d, %v", n, err)
	}
	if len(bodies(t, s, "old")) != 0 || len(bodies(t, s, "new")) != 2 {
		t.Fatalf("old %v new %v", bodies(t, s, "old"), bodies(t, s, "new"))
	}
}
