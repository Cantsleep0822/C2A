package repository

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"
)

// APIKey 是访问密钥。
type APIKey struct {
	ID        int64  `json:"id" gorm:"primaryKey"`
	Key       string `json:"key" gorm:"uniqueIndex;not null;column:key"`
	Name      string `json:"name" gorm:"not null;default:''"`
	Enabled   bool   `json:"enabled" gorm:"not null;default:true"`
	CreatedAt string `json:"created_at" gorm:"not null;default:''"`
}

// GenerateAPIKey 生成随机密钥。
func GenerateAPIKey() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "sk-" + hex.EncodeToString(b), nil
}

// ListAPIKeys 返回全部密钥。
func ListAPIKeys() []APIKey {
	out, _ := ListAPIKeysContext(context.Background())
	return out
}

func ListAPIKeysContext(parent context.Context) ([]APIKey, error) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	out := []APIKey{}
	err := db.WithContext(ctx).Order("id ASC").Find(&out).Error
	return out, err
}

// CreateAPIKey 新建密钥。
func CreateAPIKey(name, value string) (APIKey, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	db := db.WithContext(ctx)
	if value == "" {
		var err error
		if value, err = GenerateAPIKey(); err != nil {
			return APIKey{}, err
		}
	}
	k := APIKey{Key: value, Name: name, Enabled: true, CreatedAt: nowUTC()}
	if err := db.Create(&k).Error; err != nil {
		return APIKey{}, err
	}
	return k, nil
}

// DeleteAPIKey 删除密钥。
func DeleteAPIKey(id int64) int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	db := db.WithContext(ctx)
	res := db.Delete(&APIKey{}, id)
	if res.Error != nil {
		return 0
	}
	return int(res.RowsAffected)
}

// ValidateAPIKey 校验密钥。
func ValidateAPIKey(value string) bool {
	valid, _ := ValidateAPIKeyContext(context.Background(), value)
	return valid
}

func ValidateAPIKeyContext(parent context.Context, value string) (bool, error) {
	if value == "" {
		return false, nil
	}
	if db == nil {
		return false, fmt.Errorf("key database unavailable")
	}
	var cnt int64
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	if err := readWithRetry(ctx, func() error {
		cnt = 0
		return db.WithContext(ctx).Model(&APIKey{}).Where("key = ? AND enabled = 1", value).Count(&cnt).Error
	}); err != nil {
		return false, err
	}
	return cnt > 0, nil
}
