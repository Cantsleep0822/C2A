package main

import (
	"fmt"
	"log/slog"
	"os"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"claude2api/internal/router"
	"claude2api/internal/service"
)

func main() {
	if err := run(); err != nil {
		slog.Error("[启动] 服务退出", "err", err)
		os.Exit(1)
	}
}

func run() error {
	if err := config.Load(); err != nil {
		return err
	}
	if err := repository.InitDB(); err != nil {
		return fmt.Errorf("数据库初始化失败: %w", err)
	}
	defer repository.CloseDB()
	if err := repository.ConfigureSettings(); err != nil {
		return fmt.Errorf("配置加载失败: %w", err)
	}
	if err := config.Validate(); err != nil {
		return fmt.Errorf("配置无效: %w", err)
	}
	service.StartAccountQuotaMonitor()
	defer service.CloseAccountQuotaMonitor()
	defer service.CloseNativeSessions()
	stopMonitor := service.StartAccountStatusMonitor()
	defer stopMonitor()
	return router.RunServer()
}
