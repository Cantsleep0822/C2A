package service

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
)

// RawMessage keeps integers, opaque signatures, empty values and unknown
// content fields intact. Snapshots exist only during an actual migration.
type nativeSourceSnapshot struct {
	ID       string            `json:"uuid"`
	Leaf     string            `json:"current_leaf_message_uuid"`
	Messages []json.RawMessage `json:"chat_messages"`
	Settings json.RawMessage   `json:"settings"`
	Project  json.RawMessage   `json:"project_uuid"`
	Upgraded bool              `json:"workspace_upgraded"`
}

type nativeSourceMessage struct {
	ID, Parent string
	Fields     map[string]json.RawMessage
}

func (b *claudeNativeBackend) sourceSnapshot(ctx context.Context) (*nativeSourceSnapshot, error) {
	var snap nativeSourceSnapshot
	if err := b.client.fetchConversation(ctx, b.baseURL, b.conversation, &snap); err != nil {
		return nil, err
	}
	if snap.ID != b.conversation || snap.Messages == nil {
		return nil, recoveryError("snapshot", "Native conversation identity or full history is missing")
	}
	return &snap, nil
}

func nativeSourceBranch(snap *nativeSourceSnapshot, leaf string) ([]nativeSourceMessage, error) {
	byID := make(map[string]nativeSourceMessage, len(snap.Messages))
	for _, raw := range snap.Messages {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			return nil, recoveryError("snapshot", "Invalid native message")
		}
		m := nativeSourceMessage{Fields: fields}
		_ = json.Unmarshal(fields["uuid"], &m.ID)
		parent, present := fields["parent_message_uuid"]
		if !present || json.Unmarshal(parent, &m.Parent) != nil {
			return nil, recoveryError("incomplete", "Native branch has no verifiable parent identity")
		}
		if m.ID == "" {
			return nil, recoveryError("snapshot", "Native message has no identity")
		}
		if _, exists := byID[m.ID]; exists {
			return nil, recoveryError("snapshot", "Duplicate native message identity")
		}
		byID[m.ID] = m
	}
	var reverse []nativeSourceMessage
	seen := map[string]bool{}
	for leaf != "" && leaf != "00000000-0000-4000-8000-000000000000" {
		m, ok := byID[leaf]
		if !ok || seen[leaf] {
			return nil, recoveryError("incomplete", "Native history branch is incomplete or cyclic")
		}
		seen[leaf] = true
		reverse = append(reverse, m)
		leaf = m.Parent
	}
	if len(reverse) == 0 {
		return nil, recoveryError("incomplete", "Native history branch is empty")
	}
	branch := make([]nativeSourceMessage, len(reverse))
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
