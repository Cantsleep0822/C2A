package service

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"
)

type abortableNative struct {
	*fakeNative
	aborts       atomic.Int32
	validContext atomic.Bool
	opening      chan struct{}
}

func (b *abortableNative) Open(ctx context.Context, parent string, r NativeRequest) (io.ReadCloser, error) {
	if b.opening != nil {
		close(b.opening)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return b.fakeNative.Open(ctx, parent, r)
}

func (b *abortableNative) Abort(ctx context.Context) error {
	b.aborts.Add(1)
	deadline, ok := ctx.Deadline()
	b.validContext.Store(ctx.Err() == nil && ok && time.Until(deadline) > 0 && time.Until(deadline) <= 5*time.Second)
	return nil
}

func TestNativeAbortsOnlyAbandonedCompletion(t *testing.T) {
	for _, scenario := range []string{"protocol_failure", "cancelled_open", "cancelled_read", "expiry", "tool_yield", "completed"} {
		t.Run(scenario, func(t *testing.T) {
			m, backends := nativeFixture(t, 1)
			b := &abortableNative{fakeNative: backends["account-0"]}
			m.backend = func(context.Context, string, string) (NativeBackend, error) { return b, nil }
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			want := int32(1)
			switch scenario {
			case "protocol_failure":
				go b.send(t, `{"type":"content_block_delta","index":42,"delta":{"type":"input_json_delta","partial_json":"{}"}}`)
				_, err := m.Run(ctx, nativeReq(), nil)
				requireNativeError(t, err, "native_protocol_error")
			case "cancelled_open":
				b.opening = make(chan struct{})
				go func() { <-b.opening; cancel() }()
				_, err := m.Run(ctx, nativeReq(), nil)
				requireNativeError(t, err, "request_cancelled")
			case "cancelled_read":
				_, err := m.Run(ctx, nativeReq(), func(e NativeEvent) {
					if e.Type == "ready" {
						cancel()
					}
				})
				requireNativeError(t, err, "request_cancelled")
			case "expiry", "tool_yield":
				go b.send(t, toolEvents("abort-call")...)
				if _, err := m.Run(ctx, nativeReq(), nil); err != nil {
					t.Fatal(err)
				}
				if b.aborts.Load() != 0 {
					t.Fatal("successful tool yield stopped upstream")
				}
				if scenario == "expiry" {
					m.expire(time.Now().Add(m.ttl + time.Second))
				} else {
					m.Close()
				}
			case "completed":
				want = 0
				go b.send(t, finalEvents...)
				if _, err := m.Run(ctx, nativeReq(), nil); err != nil {
					t.Fatal(err)
				}
				m.Close()
			}
			select {
			case <-b.closed:
			case <-time.After(time.Second):
				t.Fatal("backend was not closed")
			}
			if b.aborts.Load() != want || want > 0 && !b.validContext.Load() {
				t.Fatal("wrong abort count or cancelled cleanup context")
			}
			m.Close()
			if b.aborts.Load() != want {
				t.Fatal("duplicate stop")
			}
		})
	}
}
