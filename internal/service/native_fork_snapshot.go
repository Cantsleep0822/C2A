package service

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"time"
)

// RawMessage keeps integers, opaque signatures, empty values and unknown
// content fields intact. Snapshots exist only during an actual migration.
type nativeForkSnapshot struct {
	ID       string            `json:"uuid"`
	Leaf     string            `json:"current_leaf_message_uuid"`
	Messages []json.RawMessage `json:"chat_messages"`
	Settings json.RawMessage   `json:"settings"`
	Project  json.RawMessage   `json:"project_uuid"`
	Upgraded bool              `json:"workspace_upgraded"`
}

type nativeForkMessage struct {
	ID, Parent string
	Fields     map[string]json.RawMessage
}

func (b *claudeNativeBackend) forkSnapshot(ctx context.Context) (*nativeForkSnapshot, error) {
	var snap nativeForkSnapshot
	if err := b.client.fetchConversation(ctx, b.baseURL, b.conversation, &snap); err != nil {
		return nil, err
	}
	if snap.ID != b.conversation || snap.Messages == nil {
		return nil, forkError("snapshot", "Native conversation identity or full history is missing")
	}
	return &snap, nil
}

func nativeForkBranch(snap *nativeForkSnapshot, leaf string) ([]nativeForkMessage, error) {
	byID := make(map[string]nativeForkMessage, len(snap.Messages))
	for _, raw := range snap.Messages {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			return nil, forkError("snapshot", "Invalid native message")
		}
		m := nativeForkMessage{Fields: fields}
		_ = json.Unmarshal(fields["uuid"], &m.ID)
		parent, present := fields["parent_message_uuid"]
		if !present || json.Unmarshal(parent, &m.Parent) != nil {
			return nil, forkError("incomplete", "Native branch has no verifiable parent identity")
		}
		if m.ID == "" {
			return nil, forkError("snapshot", "Native message has no identity")
		}
		if _, exists := byID[m.ID]; exists {
			return nil, forkError("snapshot", "Duplicate native message identity")
		}
		byID[m.ID] = m
	}
	var reverse []nativeForkMessage
	seen := map[string]bool{}
	for leaf != "" && leaf != "00000000-0000-4000-8000-000000000000" {
		m, ok := byID[leaf]
		if !ok || seen[leaf] {
			return nil, forkError("incomplete", "Native history branch is incomplete or cyclic")
		}
		seen[leaf] = true
		reverse = append(reverse, m)
		leaf = m.Parent
	}
	if len(reverse) == 0 {
		return nil, forkError("incomplete", "Native history branch is empty")
	}
	branch := make([]nativeForkMessage, len(reverse))
	for i := range reverse {
		branch[len(reverse)-1-i] = reverse[i]
	}
	return branch, nil
}

func sameNativeRawJSON(a, b json.RawMessage) bool {
	if len(a) == 0 || len(b) == 0 {
		return len(a) == len(b)
	}
	decode := func(data []byte) (any, error) {
		var v any
		d := json.NewDecoder(bytes.NewReader(data))
		d.UseNumber()
		err := d.Decode(&v)
		return v, err
	}
	x, e1 := decode(a)
	y, e2 := decode(b)
	return e1 == nil && e2 == nil && reflect.DeepEqual(x, y)
}

func nativeForkMessageEqual(a, b nativeForkMessage) bool {
	// Only routing/display metadata may differ. Content, signatures, tool IDs,
	// result bytes, attachment references and every unrecognized field must
	// remain equal. An unverifiable file-ID remap is a failure, not evidence
	// that two similarly named files contain the same bytes.
	ignore := map[string]bool{"uuid": true, "parent_message_uuid": true, "conversation_uuid": true, "updated_at": true, "index": true, "nOptions": true, "siblingUuids": true}
	for k, v := range a.Fields {
		if !ignore[k] && !sameNativeRawJSON(v, b.Fields[k]) {
			return false
		}
	}
	for k := range b.Fields {
		if !ignore[k] {
			if _, ok := a.Fields[k]; !ok {
				return false
			}
		}
	}
	return true
}

func validateNativeFork(source *nativeForkSnapshot, branch []nativeForkMessage, candidate *nativeForkSnapshot) (string, error) {
	if candidate.Upgraded {
		return "", forkError("upgraded", "Fork requires a different generation protocol; original native session retained")
	}
	if !sameNativeRawJSON(source.Settings, candidate.Settings) || !sameNativeRawJSON(source.Project, candidate.Project) {
		return "", forkError("settings", "Native fork changed conversation settings or project context")
	}
	// The operation forks one branch into a fresh chat. Extra messages are as
	// suspicious as missing ones; never select a same-looking suffix.
	if len(candidate.Messages) != len(branch) {
		return "", forkError("incomplete", "Native branch copy has not reached its full message count")
	}
	leaf := candidate.Leaf
	if leaf == "" {
		parents := map[string]bool{}
		ids := map[string]bool{}
		for _, raw := range candidate.Messages {
			var m struct {
				ID     string `json:"uuid"`
				Parent string `json:"parent_message_uuid"`
			}
			if json.Unmarshal(raw, &m) != nil {
				return "", forkError("snapshot", "Invalid copied message")
			}
			ids[m.ID] = true
			parents[m.Parent] = true
		}
		for id := range ids {
			if !parents[id] {
				if leaf != "" {
					return "", forkError("branch", "Ambiguous copied branch")
				}
				leaf = id
			}
		}
	}
	copyBranch, err := nativeForkBranch(candidate, leaf)
	if err != nil {
		return "", err
	}
	if len(copyBranch) != len(branch) {
		return "", forkError("incomplete", "Native copied branch is incomplete")
	}
	for i := range branch {
		if !nativeForkMessageEqual(branch[i], copyBranch[i]) {
			return "", forkError("state_mismatch", "Native fork changed message content, thinking, tools, results or attachment references")
		}
	}
	return leaf, nil
}

func nativeForkPause(ctx context.Context, milliseconds int) error {
	t := time.NewTimer(time.Duration(milliseconds) * time.Millisecond)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (b *claudeNativeBackend) copyNativeBranch(ctx context.Context, source *claudeNativeBackend, parent string) (string, error) {
	return b.copyNativeBranchMode(ctx, source, parent, true)
}

func (b *claudeNativeBackend) copyNativeBranchMode(ctx context.Context, source *claudeNativeBackend, parent string, completedOnly bool) (string, error) {
	snapshot, err := source.forkSnapshot(ctx)
	if err != nil {
		return "", forkError("source_read", "Source conversation could not be read for native comparison")
	}
	if snapshot.Upgraded {
		return "", forkError("upgraded", "Source chat does not support the legacy native fork generation path")
	}
	branch, err := nativeForkBranch(snapshot, parent)
	if err != nil {
		return "", err
	}
	var sender, stop string
	_ = json.Unmarshal(branch[len(branch)-1].Fields["sender"], &sender)
	_ = json.Unmarshal(branch[len(branch)-1].Fields["stop_reason"], &stop)
	if sender != "assistant" || (completedOnly && stop != "end_turn" && stop != "stop_sequence") {
		return "", forkError("active_turn", "The source has no completed assistant checkpoint; pending or interrupted tools cannot be transplanted as a new user turn")
	}
	id, applied, err := b.performNativeAction(ctx, map[string]any{"continueBranchAsNewChat": map[string]any{"sourceConversationId": source.conversation, "throughMessageId": parent}})
	if err != nil {
		return "", err
	}
	if !applied {
		if err = b.awaitNativeAck(ctx, id); err != nil {
			return "", err
		}
	}
	var last error
	for attempt := 0; attempt < 6; attempt++ {
		copy, readErr := b.forkSnapshot(ctx)
		if readErr == nil {
			leaf, verifyErr := validateNativeFork(snapshot, branch, copy)
			if verifyErr == nil {
				b.copiedToolIDs = nativeForkToolIDs(branch)
				return leaf, nil
			}
			last = verifyErr
		} else {
			last = readErr
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if attempt < 5 {
			if err = nativeForkPause(ctx, min(100<<attempt, 800)); err != nil {
				return "", err
			}
		}
	}
	return "", last
}
