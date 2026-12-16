package config

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// Settings 是运行时配置。
type Settings struct {
	Proxy                      string `json:"proxy" yaml:"proxy,omitempty"`
	WebHost                    string `json:"web_host" yaml:"web_host"`
	WebPort                    int    `json:"web_port" yaml:"-"`
	WebUCHost                  string `json:"-" yaml:"web_uc_host"`
	AdminPassword              string `json:"-" yaml:"admin_password,omitempty"`
	StatusCheckIntervalSeconds int    `json:"status_check_interval_seconds" yaml:"status_check_seconds"`
	RetryCount                 int    `json:"retry_count" yaml:"retry_count"`
	ChatDelete                 bool   `json:"chat_delete" yaml:"delete_chat"`
	RemoveInvalidAccount       bool   `json:"remove_invalid_account" yaml:"remove_invalid_account"`
	DetailedAPILog             bool   `json:"detailed_api_log" yaml:"detailed_api_log"`
	AutoModeModel              string `json:"auto_mode_model" yaml:"auto_mode_model"`
	AutoModeEffort             string `json:"auto_mode_effort" yaml:"auto_mode_effort"`
	SessionTitleModel          string `json:"session_title_model" yaml:"session_title_model"`
	SessionTitleEffort         string `json:"session_title_effort" yaml:"session_title_effort"`
}

// An empty setting inherits the caller's choice. "auto" explicitly delegates
// the intensity to the upstream model, even when the caller supplied a level.
func EffortLevels() []string {
	return []string{"auto", "low", "medium", "high", "xhigh", "max"}
}

func ValidEffort(level string) bool {
	return slices.Contains(EffortLevels(), level)
}

var (
	ErrInvalidSetting     = fmt.Errorf("配置值无效")
	ErrInvalidTaskSetting = fmt.Errorf("辅助请求配置无效")
	modelID               = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,127}$`)
)

func (s Settings) validateTasks() error {
	for _, name := range []string{s.AutoModeModel, s.SessionTitleModel} {
		if name != "" && (!modelID.MatchString(name) || strings.HasSuffix(name, "-thinking")) {
			return fmt.Errorf("%w，请填写不带思考后缀的模型 ID 或留空", ErrInvalidTaskSetting)
		}
	}
	for _, level := range []string{s.AutoModeEffort, s.SessionTitleEffort} {
		if level != "" && !ValidEffort(level) {
			return fmt.Errorf("%w，思考强度可留空或选择 %s", ErrInvalidTaskSetting, strings.Join(EffortLevels(), "、"))
		}
	}
	return nil
}

const (
	minStatusCheckSeconds       = 6 * 60 * 60
	maxStatusCheckSeconds int64 = int64((1<<63 - 1) / time.Second)
)

var ErrInvalidStatusCheckInterval = fmt.Errorf("刷新间隔必须为 %d 到 %d 秒之间的整数", minStatusCheckSeconds, maxStatusCheckSeconds)

func boundedStatusCheckSeconds(seconds int) int {
	return int(min(max(int64(seconds), int64(minStatusCheckSeconds)), maxStatusCheckSeconds))
}

var (
	baseDir    string
	configPath string

	current         Settings
	currentMu       sync.RWMutex // Protects only the published snapshot.
	writeMu         sync.Mutex   // Serializes configuration changes through persistence.
	persistSettings func([]byte) error
)

// Load 加载配置。
func Load() error {
	writeMu.Lock()
	defer writeMu.Unlock()
	exe, err := os.Executable()
	if err == nil {
		baseDir = filepath.Dir(exe)
	} else {
		baseDir, _ = os.Getwd()
	}
	// 开发运行时优先使用当前目录的配置。
	if wd, err := os.Getwd(); err == nil {
		_, e1 := os.Stat(filepath.Join(wd, "config.yaml"))
		_, e2 := os.Stat(filepath.Join(wd, "config.example.yaml"))
		if e1 == nil || e2 == nil {
			baseDir = wd
		}
	}
	configPath = filepath.Join(baseDir, "config.yaml")
	ensureConfig(configPath)
	next := Settings{WebHost: "127.0.0.1", WebPort: 8787, WebUCHost: "localhost", StatusCheckIntervalSeconds: minStatusCheckSeconds, ChatDelete: true}
	data, err := os.ReadFile(configPath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("读取 config.yaml 失败: %w", err)
	}
	if err := yaml.Unmarshal(data, &next); err != nil {
		return fmt.Errorf("config.yaml 格式错误: %w", err)
	}
	applyEnvironment(&next)
	next.Proxy = strings.TrimSpace(next.Proxy)
	next.AdminPassword = strings.TrimSpace(next.AdminPassword)
	next.WebHost = strings.TrimSpace(next.WebHost)
	if next.WebHost == "" {
		next.WebHost = "127.0.0.1"
	}
	next.WebUCHost = strings.TrimSpace(next.WebUCHost)
	if next.WebUCHost == "" {
		next.WebUCHost = "localhost"
	}
	next.StatusCheckIntervalSeconds = boundedStatusCheckSeconds(next.StatusCheckIntervalSeconds)
	publish(next)
	return nil
}

func Get() Settings {
	currentMu.RLock()
	defer currentMu.RUnlock()
	return current
}

func publish(next Settings) {
	currentMu.Lock()
	current = next
	currentMu.Unlock()
}

// ensureConfig 缺配置时复制示例文件。
func ensureConfig(path string) {
	if _, err := os.Stat(path); err == nil {
		return
	}
	example := filepath.Join(filepath.Dir(path), "config.example.yaml")
	data, err := os.ReadFile(example)
	if err != nil {
		slog.Warn("[配置] 未找到 config.yaml，也无 config.example.yaml 可复制，使用内置默认值", "err", err)
		return
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		slog.Warn("[配置] 复制 config.example.yaml 失败，使用内置默认值", "err", err)
		return
	}
	slog.Info("[配置] 未找到 config.yaml，已从 config.example.yaml 复制生成", "path", path)
}

// DataDir 返回数据目录。
func DataDir() string {
	if dir := os.Getenv("DATA_DIR"); dir != "" {
		return dir
	}
	return filepath.Join(baseDir, "data")
}

// DBPath 返回数据库路径。
func DBPath() string {
	return filepath.Join(DataDir(), "app.db")
}

func writeConfig(s Settings) error {
	// Environment secrets must never be copied to the runtime settings row.
	if persistSettings != nil {
		if _, ok := os.LookupEnv("ADMIN_PASSWORD"); ok {
			s.AdminPassword = ""
		}
		if _, ok := os.LookupEnv("CLAUDE_PROXY"); ok {
			s.Proxy = ""
		}
	}
	data, err := yaml.Marshal(&s)
	if err != nil {
		return err
	}
	if persistSettings != nil {
		return persistSettings(data)
	}
	return os.WriteFile(configPath, data, 0o600)
}

func Update(patch map[string]any) (Settings, error) {
	writeMu.Lock()
	defer writeMu.Unlock()
	previous := Get()
	next := previous
	taskFields := map[string]*string{
		"auto_mode_model": &next.AutoModeModel, "auto_mode_effort": &next.AutoModeEffort,
		"session_title_model": &next.SessionTitleModel, "session_title_effort": &next.SessionTitleEffort,
	}
	for k, v := range patch {
		if field, ok := taskFields[k]; ok {
			value, ok := v.(string)
			if !ok {
				return previous, fmt.Errorf("%w，%s 必须是字符串", ErrInvalidTaskSetting, k)
			}
			*field = strings.TrimSpace(value)
			continue
		}
		switch k {
		case "proxy", "admin_password":
			value, ok := v.(string)
			value = strings.TrimSpace(value)
			if !ok || k == "admin_password" && value == "" {
				return previous, fmt.Errorf("%w，%s", ErrInvalidSetting, k)
			}
			if k == "proxy" {
				next.Proxy = value
			} else {
				next.AdminPassword = value
			}
		case "status_check_interval_seconds":
			text := strings.TrimSpace(fmt.Sprint(v))
			if number, ok := v.(float64); ok {
				text = strconv.FormatFloat(number, 'f', -1, 64)
			}
			seconds, err := strconv.Atoi(text)
			if err != nil || seconds != boundedStatusCheckSeconds(seconds) {
				return previous, ErrInvalidStatusCheckInterval
			}
			next.StatusCheckIntervalSeconds = seconds
		case "retry_count":
			count, err := strconv.Atoi(strings.TrimSpace(fmt.Sprint(v)))
			if err != nil || count < 0 {
				return previous, fmt.Errorf("%w，%s", ErrInvalidSetting, k)
			}
			next.RetryCount = count
		case "chat_delete", "remove_invalid_account", "detailed_api_log":
			flag, err := strconv.ParseBool(strings.TrimSpace(fmt.Sprint(v)))
			if err != nil {
				return previous, fmt.Errorf("%w，%s", ErrInvalidSetting, k)
			}
			switch k {
			case "chat_delete":
				next.ChatDelete = flag
			case "remove_invalid_account":
				next.RemoveInvalidAccount = flag
			case "detailed_api_log":
				next.DetailedAPILog = flag
			}
		}
	}
	if err := next.validateTasks(); err != nil {
		return previous, err
	}
	applyEnvironment(&next)
	if err := writeConfig(next); err != nil {
		return previous, err
	}
	publish(next)
	return next, nil
}

// Environment-owned secrets and deployment settings take precedence over the
// persisted UI configuration, both at startup and after edits.
func applyEnvironment(s *Settings) {
	for key, target := range map[string]*string{"ADMIN_PASSWORD": &s.AdminPassword, "WEB_HOST": &s.WebHost, "WEB_UC_HOST": &s.WebUCHost, "CLAUDE_PROXY": &s.Proxy} {
		if value, ok := os.LookupEnv(key); ok {
			*target = strings.TrimSpace(value)
		}
	}
	if value := os.Getenv("PORT"); value != "" {
		if n, err := strconv.Atoi(value); err == nil && n > 0 && n < 65536 {
			s.WebPort = n
			if strings.TrimSpace(os.Getenv("WEB_HOST")) == "" {
				s.WebHost = "0.0.0.0"
			}
		}
	}
}

// ConfigurePersistence restores durable settings before accepting requests.
func ConfigurePersistence(data []byte, save func([]byte) error) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	next := Get()
	if len(data) > 0 {
		if err := yaml.Unmarshal(data, &next); err != nil {
			return err
		}
	}
	applyEnvironment(&next)
	if err := next.validateTasks(); err != nil {
		return err
	}
	next.StatusCheckIntervalSeconds = boundedStatusCheckSeconds(next.StatusCheckIntervalSeconds)
	persistSettings = save
	publish(next)
	return nil
}

func Validate() error {
	s := Get()
	if err := s.validateTasks(); err != nil {
		return err
	}
	if s.AdminPassword == "" {
		return fmt.Errorf("ADMIN_PASSWORD must be configured")
	}
	if os.Getenv("RENDER") == "true" && os.Getenv("TURSO_DATABASE_URL") == "" {
		return fmt.Errorf("TURSO_DATABASE_URL is required on Render")
	}
	return nil
}
