package service

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"claude2api/internal/utils"

	"golang.org/x/mod/semver"
)

var versionClient = &http.Client{Timeout: 5 * time.Second}
var versionCache struct {
	sync.Mutex
	checkedAt time.Time
	latest    string
	err       error
}

// Update checks are opt-in for this integration build. The original upstream
// releases do not contain its native transport or Turso support.
func UpdateCheckEnabled() bool {
	return strings.TrimSpace(os.Getenv("UPDATE_CHECK_URL")) != ""
}

// LatestVersion 缓存自选发布源的版本，失败时保留真实错误。
func LatestVersion() (string, error) {
	if !UpdateCheckEnabled() {
		return "", nil
	}
	versionCache.Lock()
	defer versionCache.Unlock()
	if time.Since(versionCache.checkedAt) < time.Hour {
		return versionCache.latest, versionCache.err
	}
	versionCache.latest, versionCache.err = fetchLatestVersion()
	versionCache.checkedAt = time.Now()
	if versionCache.err != nil {
		slog.Warn("[版本检查] 读取 VERSION 失败", "err", utils.RedactMedia(versionCache.err.Error()))
	}
	return versionCache.latest, versionCache.err
}

func SemanticVersion(version string) string {
	if tail, ok := strings.CutPrefix(version, "V"); ok {
		return "v" + tail
	}
	return version
}

func fetchLatestVersion() (string, error) {
	target := strings.TrimSpace(os.Getenv("UPDATE_CHECK_URL"))
	if !strings.HasPrefix(target, "https://") {
		return "", fmt.Errorf("UPDATE_CHECK_URL must use HTTPS")
	}
	response, err := versionClient.Get(target)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 4096))
	if err != nil {
		return "", err
	}
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("VERSION HTTP %d", response.StatusCode)
	}
	var latest string
	if _, err := fmt.Sscan(string(body), &latest); err != nil {
		return "", fmt.Errorf("VERSION 解析失败: %w", err)
	}
	if !semver.IsValid(SemanticVersion(latest)) {
		return "", fmt.Errorf("VERSION 不是语义化版本")
	}
	return latest, nil
}
