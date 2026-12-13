package native

import (
	"context"
	"log/slog"
)

// Fallback calls Primary, and sends the same call once to Secondary when
// Primary fails with a rate limit or an authentication error (Retryable).
// The next call tries Primary again. Secondary's llm span records
// roomd.fallback=true.
type Fallback struct {
	Primary, Secondary Model
	Log                *slog.Logger
}

// Chat implements Model.
func (f *Fallback) Chat(ctx context.Context, msgs []Message, tools []Tool) (Answer, error) {
	ans, err := f.Primary.Chat(ctx, msgs, tools)
	if err == nil || !Retryable(err) || ctx.Err() != nil {
		return ans, err
	}
	if f.Log != nil {
		f.Log.Warn("native: model call failed; trying the fallback", "err", err)
	}
	return f.Secondary.Chat(context.WithValue(ctx, fallbackKey{}, true), msgs, tools)
}
