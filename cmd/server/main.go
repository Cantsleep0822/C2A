package main

import (
	"log/slog"
	"os"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"claude2api/internal/router"
	"claude2api/internal/service"
)

func main() {
	config.Load()
	if err := repository.InitDB(); err != nil {
		slog.Error("[启动] 数据库初始化失败", "err", err)
		os.Exit(1)
	}
	defer repository.CloseDB()
	if err := repository.ConfigureSettings(); err != nil {
		slog.Error("配置加载失败", "err", err)
		os.Exit(1)
	}
	if err := config.Validate(); err != nil {
		slog.Error("配置无效", "err", err)
		os.Exit(1)
	}
	defer service.CloseNativeSessions()
	service.StartAccountStatusMonitor()
	if err := router.RunServer(); err != nil {
		slog.Error("[web] 主站启动失败", "err", err)
		os.Exit(1)
	}
}
