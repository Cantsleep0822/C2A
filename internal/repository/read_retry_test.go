package repository

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestReadRetriesBoundedAndNeverRetryPermissions(t *testing.T) {
	for _, tc := range []struct {
		message  string
		attempts int
	}{
		{"error code 503: unavailable", 3},
		{"error code 401: expired token", 1},
		{"error code 403: forbidden", 1},
		{"schema missing; error code 503: unrelated text", 1},
	} {
		calls := 0
		err := readWithRetry(context.Background(), func() error { calls++; return fmt.Errorf("wrapped: %w", errors.New(tc.message)) })
		if err == nil || calls != tc.attempts {
			t.Fatalf("wrong retry count %q: %d", tc.message, calls)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	calls := 0
	err := readWithRetry(ctx, func() error { calls++; return errors.New("error code 503: retry") })
	if !errors.Is(err, context.DeadlineExceeded) || calls != 1 {
		t.Fatal("retry ignored caller cancellation")
	}
}
