package repository

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"time"

	"claude2api/internal/config"

	"github.com/glebarez/sqlite"
	_ "github.com/tursodatabase/libsql-client-go/libsql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var db *gorm.DB

func CloseDB() error {
	nativeLogWrites.Lock()
	nativeLogWrites.closing = true
	nativeLogWrites.Unlock()
	nativeLogWrites.pending.Wait()
	if db == nil {
		return nil
	}
	connection, err := db.DB()
	if err != nil {
		return err
	}
	return connection.Close()
}

// InitDB 初始化数据库。
func InitDB() error {
	var dialect gorm.Dialector
	var remote *sql.DB
	if target := os.Getenv("TURSO_DATABASE_URL"); target != "" {
		dsn, err := tursoDSN(target, os.Getenv("TURSO_AUTH_TOKEN"))
		if err != nil {
			return err
		}
		remote, err = sql.Open("libsql", dsn)
		if err != nil {
			return fmt.Errorf("Turso driver initialization failed")
		}
		remote.SetMaxOpenConns(4)
		remote.SetMaxIdleConns(2)
		remote.SetConnMaxIdleTime(20 * time.Second)
		remote.SetConnMaxLifetime(5 * time.Minute)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		err = remote.PingContext(ctx)
		cancel()
		if err != nil {
			remote.Close()
			return fmt.Errorf("Turso connection failed; check database URL and token")
		}
		dialect = &sqlite.Dialector{DriverName: "libsql", Conn: remote}
	} else {
		if err := os.MkdirAll(config.DataDir(), 0o700); err != nil {
			return err
		}
		dialect = sqlite.Open(config.DBPath() + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	}
	return initDatabase(dialect, remote)
}

func initDatabase(dialect gorm.Dialector, remote *sql.DB) error {
	// Each repository mutation is a single atomic statement. libSQL's implicit
	// COMMIT/ROLLBACK uses context.Background(), so skip GORM's extra transaction
	// on remote connections to preserve query cancellation through completion.
	conn, err := gorm.Open(dialect, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent), SkipDefaultTransaction: remote != nil})
	if err != nil {
		if remote != nil {
			remote.Close()
		}
		return fmt.Errorf("数据库初始化失败")
	}
	// SQLite 写操作串行，单连接更稳。
	if sqlDB, err := conn.DB(); err == nil && remote == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := conn.WithContext(ctx).AutoMigrate(&Account{}, &APIKey{}, &APILog{}, &UsageRecord{}, &AppSetting{}, &NativeContinuation{}, &NativeRecovery{}); err != nil {
		if sqlDB, e := conn.DB(); e == nil {
			sqlDB.Close()
		}
		return fmt.Errorf("数据库迁移失败")
	}
	nativeLogWrites.Lock()
	db = conn
	nativeLogWrites.closing = false
	nativeLogWrites.Unlock()
	_ = PruneNativeRecoveries(ctx)
	return nil
}

func tursoDSN(target, token string) (string, error) {
	u, err := url.Parse(target)
	if err != nil || u.Host == "" || (u.Scheme != "libsql" && u.Scheme != "https") || u.User != nil {
		return "", fmt.Errorf("TURSO_DATABASE_URL must be a libsql:// or https:// database URL")
	}
	if token == "" {
		return "", fmt.Errorf("TURSO_AUTH_TOKEN is required")
	}
	u.Scheme = "https"
	q := u.Query()
	q.Set("authToken", token)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

type AppSetting struct {
	Key   string `gorm:"primaryKey"`
	Value string
}

func ConfigureSettings() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var setting AppSetting
	err := db.WithContext(ctx).First(&setting, "key = ?", "runtime").Error
	if err != nil && err != gorm.ErrRecordNotFound {
		return fmt.Errorf("无法读取持久配置")
	}
	return config.ConfigurePersistence([]byte(setting.Value), func(data []byte) error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return db.WithContext(ctx).Save(&AppSetting{Key: "runtime", Value: string(data)}).Error
	})
}

func Ping(ctx context.Context) error {
	if db == nil {
		return fmt.Errorf("database unavailable")
	}
	conn, err := db.DB()
	if err != nil {
		return err
	}
	return conn.PingContext(ctx)
}

// nowUTC 返回 UTC 时间戳。
func nowUTC() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05Z")
}
