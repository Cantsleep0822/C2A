package adapter

import (
	"context"
	"sync"
)

// Only for independent downloads or discovery. Each job writes its own
// result slot. Tool execution and upstream conversations stay ordered.
func prepareConcurrently(parent context.Context, n int, job func(context.Context, int) error) error {
	if n == 0 {
		return nil
	}
	if err := parent.Err(); err != nil {
		return err
	}
	if n == 1 {
		return job(parent, 0)
	}
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	workers := min(4, n)
	var group sync.WaitGroup
	for first := range workers {
		group.Go(func() {
			for i := first; i < n && ctx.Err() == nil; i += workers {
				if err := job(ctx, i); err != nil {
					cancel(err)
					return
				}
			}
		})
	}
	group.Wait()
	return context.Cause(ctx)
}
