package service

import (
	"context"
	"strings"
)

// The pending backend emits new Timeline content after filtering its copied
// baseline. A receipt acknowledgement, metadata, or an empty stop cannot prove
// that the target is delivering that continuation.
func (m *NativeManager) awaitNativePendingOutput(ctx context.Context, s *nativeSession, candidate NativeBackend, parent string, events <-chan nativePacket) ([]nativePacket, error) {
	var prefix []nativePacket
	var size, nextIndex int
	var active NativeBlock
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case packet, ok := <-events:
			if !ok {
				return nil, forkError("generation_unconfirmed", "Candidate closed before delivering new output")
			}
			if packet.err != nil {
				return nil, packet.err
			}
			size += packet.size
			if size > 1<<20 || len(prefix) >= 512 {
				return nil, forkError("generation_unconfirmed", "Pending continuation prelude exceeded its bound")
			}
			prefix = append(prefix, packet)
			event := packet.event
			if limit := nativeStopError(event.stopReason()); limit != nil {
				limit.quotaHints, limit.quotaUsage = event.quotaHints, event.quotaUsage
				return nil, limit
			}
			switch event.Type {
			case "error":
				failure := nativeStreamError(event.Error.Type)
				if ne, ok := failure.(*NativeError); ok {
					ne.quotaHints, ne.quotaUsage = event.quotaHints, event.quotaUsage
				}
				return nil, failure
			case "message_start":
				if event.Message.UUID != "" && event.Message.UUID != parent {
					return nil, nativeProtocolError("pending continuation assistant identity changed")
				}
			case "message_limit":
				// Quota notices establish no new content.
			case "message_delta":
				if event.stopReason() != "" {
					return nil, forkError("generation_unconfirmed", "Candidate ended before delivering new output")
				}
			case "message_stop":
				return nil, forkError("generation_unconfirmed", "Candidate ended before delivering new output")
			case "content_block_start":
				if active.Type != "" || event.Index != nextIndex {
					return nil, nativeProtocolError("invalid pending continuation block order")
				}
				active = event.ContentBlock
				switch active.Type {
				case "text":
					if strings.TrimSpace(active.Text) != "" {
						return prefix, nil
					}
				case "thinking", "tool_use":
					// The pending backend supplies complete blocks for these types.
				default:
					return nil, nativeProtocolError("unexpected pending continuation block type")
				}
			case "content_block_delta":
				if active.Type != "text" || event.Index != nextIndex || event.Delta["type"] != "text_delta" {
					return nil, nativeProtocolError("invalid pending continuation delta")
				}
				value, ok := event.Delta["text"].(string)
				if !ok {
					return nil, nativeProtocolError("invalid pending continuation text")
				}
				if strings.TrimSpace(value) != "" {
					return prefix, nil
				}
			case "content_block_stop":
				if active.Type == "" || event.Index != nextIndex {
					return nil, nativeProtocolError("invalid pending continuation block stop")
				}
				if active.Type == "tool_use" {
					if err := m.validatePendingOutputTool(s, candidate, active); err != nil {
						return nil, err
					}
					return prefix, nil
				}
				if active.Type == "thinking" && active.Signature == "" {
					return nil, nativeProtocolError("pending continuation thinking had no signature")
				}
				active = NativeBlock{}
				nextIndex++
			default:
				return nil, nativeProtocolError("unexpected pending continuation event")
			}
		}
	}
}

func (m *NativeManager) validatePendingOutputTool(s *nativeSession, candidate NativeBackend, block NativeBlock) error {
	m.mu.Lock()
	_, seen := m.calls[s.owner+"\x00"+block.ID]
	m.mu.Unlock()
	if block.ID == "" || seen || s.pending[block.ID] || nativeCopiedToolID(candidate, block.ID) {
		return nativeProtocolError("missing or previously issued pending continuation tool ID")
	}
	if block.Field("tool_origin") == "first_party" {
		return nativeProtocolError("pending continuation requested a server tool as a client tool")
	}
	for _, tool := range s.tools {
		if block.Name == "" || tool["name"] != block.Name {
			continue
		}
		kind, _ := tool["type"].(string)
		if _, server := BuiltinToolKind(kind); server {
			break
		}
		_, block.Freeform = s.freeform[block.Name]
		if err := validateNativeToolArguments(&block, s.freeform); err != nil {
			return err
		}
		return s.pendingForkTools.admit(block.Name, block.Input, true)
	}
	return nativeProtocolError("pending continuation requested an undeclared client tool")
}

// Forward the accepted prefix once through the normal reader. Finish only
// after its output channel closes so session expiry can safely drain it.
func replayNativePendingOutput(ctx context.Context, prefix []nativePacket, events <-chan nativePacket, done chan struct{}) <-chan nativePacket {
	out := make(chan nativePacket, 2)
	go func() {
		defer close(done)
		defer close(out)
		send := func(packet nativePacket) bool {
			select {
			case <-ctx.Done():
				return false
			case out <- packet:
				return true
			}
		}
		for _, packet := range prefix {
			if !send(packet) {
				return
			}
		}
		prefix = nil
		for {
			select {
			case <-ctx.Done():
				return
			case packet, ok := <-events:
				if !ok || !send(packet) {
					return
				}
			}
		}
	}()
	return out
}
