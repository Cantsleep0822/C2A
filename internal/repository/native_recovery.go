package repository

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm/clause"
)

// Recovery is evidence, never a queue of executable tools. Only quota-failed
// turns write it. Keep the original receipt separately from delivery certainty.
type NativeRecovery struct {
	SessionID      string    `gorm:"primaryKey" json:"session_id"`
	Owner          string    `json:"-"`
	Account        string    `json:"account"`
	ConversationID string    `json:"conversation_id"`
	ParentID       string    `json:"parent_id"`
	Model          string    `json:"model"`
	Reason         string    `json:"reason"`
	Payload        []byte    `gorm:"type:blob" json:"payload"`
	ExpiresAt      time.Time `gorm:"index" json:"expires_at"`
}

func SaveNativeRecovery(ctx context.Context, state *NativeRecovery) error {
	if db == nil {
		return errors.New("database unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := db.WithContext(ctx).Clauses(clause.OnConflict{UpdateAll: true}).Create(state).Error; err != nil {
		return err
	}
	// Keep at most 64 incident records. This new table contains no executable
	// work and cannot be used to silently replay a tool after a process restart.
	return db.WithContext(ctx).Exec("DELETE FROM native_recoveries WHERE expires_at < ? OR session_id IN (SELECT session_id FROM native_recoveries ORDER BY expires_at DESC, session_id DESC LIMIT -1 OFFSET 64)", time.Now().UTC()).Error
}

func LoadNativeRecovery(ctx context.Context, session string) (*NativeRecovery, error) {
	if db == nil {
		return nil, errors.New("database unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var state NativeRecovery
	result := db.WithContext(ctx).Where("session_id = ? AND expires_at > ?", session, time.Now().UTC()).Limit(1).Find(&state)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, nil
	}
	return &state, nil
}

func PruneNativeRecoveries(ctx context.Context) error {
	if db == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return db.WithContext(ctx).Where("expires_at < ?", time.Now().UTC()).Delete(&NativeRecovery{}).Error
}
