package controller

import (
	"context"

	"github.com/gnmic/operator/internal/gnmic"
)

// latestPerTarget forwards events from in, keeping only the newest one per
// target while the consumer is busy.
//
// Each event is a full state, and applying one can cost a rate-limited status
// write. When many targets reconnect at once events arrive far faster than
// that, and working through them in order writes states that were replaced
// minutes ago over the current one. A newer event takes the place of the
// waiting one, so a target that keeps changing does not lose its turn, and at
// most one event waits per target.
//
// It never makes the sender wait for the consumer, and stops when ctx is done.
func latestPerTarget(ctx context.Context, in <-chan gnmic.SSEEvent) <-chan gnmic.SSEEvent {
	out := make(chan gnmic.SSEEvent)
	go func() {
		waiting := make(map[string]gnmic.SSEEvent)
		var order []string
		for {
			// With nothing waiting, send is nil and its case never runs.
			var send chan<- gnmic.SSEEvent
			var next gnmic.SSEEvent
			if len(order) > 0 {
				send, next = out, waiting[order[0]]
			}
			select {
			case <-ctx.Done():
				return
			case event := <-in:
				name := event.Data.Name
				if _, ok := waiting[name]; !ok {
					order = append(order, name)
				}
				waiting[name] = event
			case send <- next:
				delete(waiting, order[0])
				order = order[1:]
			}
		}
	}()
	return out
}
