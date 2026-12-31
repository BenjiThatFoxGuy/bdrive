package tgc

import (
	"context"
	"fmt"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/tgdrive/teldrive/internal/activity"
)

// ActivityNotes tells the current activity what Telegram is making it wait on.
// It must be the innermost middleware so that it sees every attempt.
func ActivityNotes() telegram.Middleware {
	return telegram.MiddlewareFunc(func(next tg.Invoker) telegram.InvokeFunc {
		return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
			err := next.Invoke(ctx, input, output)
			if wait, ok := tgerr.AsFloodWait(err); ok {
				activity.Note(ctx, fmt.Sprintf("Telegram asked us to wait %s", wait))
			} else if err != nil && ctx.Err() == nil {
				activity.Note(ctx, "Telegram error: "+err.Error())
			}
			return err
		}
	})
}
