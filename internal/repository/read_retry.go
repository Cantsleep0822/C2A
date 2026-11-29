package repository

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"strings"
	"time"
)

// Only idempotent SELECTs use this helper. Preserve the original five-second
// caller deadline and return permanent/auth/schema errors immediately. No stale
// credential cache and no retry of writes, completions or tool results.
func readWithRetry(ctx context.Context, read func() error) error {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := read()
		if err == nil || attempt >= 2 || !transientReadError(err) {
			return err
		}
		timer := time.NewTimer(time.Duration(attempt+1) * 100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func transientReadError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, driver.ErrBadConn) {
		return true
	}
	var network net.Error
	if errors.As(err, &network) {
		return network.Timeout() || network.Temporary()
	}
	// libSQL currently wraps HTTP status in an unexported/plain error. Match
	// its exact prefix, never arbitrary response-body text or a credential.
	for current := err; current != nil; current = errors.Unwrap(current) {
		for _, prefix := range []string{"error code 429:", "error code 502:", "error code 503:", "error code 504:"} {
			if strings.HasPrefix(current.Error(), prefix) {
				return true
			}
		}
	}
	return false
}
