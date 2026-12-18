package repository

import (
	"context"
	"errors"
	"time"
)

// NativeContinuation locates a finished turn in an upstream conversation.
// Tool arguments, results, instructions and account credentials stay out of it.
type NativeContinuation struct {
	SessionID           string `gorm:"primaryKey"`
	Owner               string `gorm:"index:native_client_history,priority:1;index:native_server_history,priority:1"`
	ClientCallID        string `gorm:"index:native_client_history,priority:2"`
	ServerCallID        string `gorm:"index:native_server_history,priority:2"`
	Account             string
	OrganizationID      string
	ConversationID      string
	ParentID            string
	Model               string
	ContainerID         string
	EnabledSettings     []string `gorm:"type:text;serializer:json"`
	HasTools            bool
	HasSystem           bool
	PromptState         *NativePromptState `gorm:"type:text;serializer:json"`
	ProtectedAfterQuota bool
}

// A retained conversation already contains its delivered instructions. Match
// the caller's resubmitted prefix without persisting the instructions themselves.
type NativePromptState struct {
	SystemBytes    int    `json:"system_bytes"`
	SystemSHA256   string `json:"system_sha256"`
	ClientTools    bool   `json:"client_tools"`
	ExtendedSearch bool   `json:"extended_search,omitempty"`
	Workspace      string `json:"workspace,omitempty"`
	// Scoped to the saved conversation. No image bytes, filenames or prompts.
	ReceiptImages map[string]string `json:"receipt_images,omitempty"`
}

func LoadNativeContinuation(parent context.Context, owner, sessionID, callID string) (*NativeContinuation, error) {
	if sessionID == "" && callID == "" {
		return nil, nil
	}
	if db == nil {
		return nil, errors.New("database unavailable")
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	var matches []NativeContinuation
	err := readWithRetry(ctx, func() error {
		// An executed GORM chain retains its error. Start a fresh SELECT on retry.
		matches = nil
		query := db.WithContext(ctx).Where("owner = ?", owner)
		if sessionID != "" {
			query = query.Where("session_id = ?", sessionID)
		} else {
			query = query.Where("client_call_id = ? OR server_call_id = ?", callID, callID)
		}
		return query.Limit(2).Find(&matches).Error
	})
	if err != nil || len(matches) != 1 {
		return nil, err
	}
	return &matches[0], nil
}

func SaveNativeContinuation(parent context.Context, state *NativeContinuation) error {
	if db == nil {
		return errors.New("database unavailable")
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	return db.WithContext(ctx).Create(state).Error
}

// Claiming a saved turn deletes the old checkpoint before a new upstream
// completion opens. A second worker with the same snapshot cannot claim it.
// An explicit session cancellation can remove any checkpoint for that owner.
func RemoveNativeContinuation(parent context.Context, owner, sessionID, parentID string) (bool, error) {
	if db == nil {
		return false, errors.New("database unavailable")
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	query := db.WithContext(ctx).Where("owner = ? AND session_id = ?", owner, sessionID)
	if parentID != "" {
		query = query.Where("parent_id = ?", parentID)
	}
	result := query.Delete(&NativeContinuation{})
	return result.RowsAffected == 1, result.Error
}
