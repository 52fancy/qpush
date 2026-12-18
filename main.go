// Command qpush is a single-user QQ push gateway.
//
// Automation tasks POST {"title":"...","body":"..."} to /notific. qpush lays the
// message out as plain text and forwards it to the bound QQ user with msg_type=0.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func envOrDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	listenAddress := envOrDefault("ADDR", "127.0.0.1:8080")
	dataDirectory := envOrDefault("DATA_DIR", "./data")

	store, err := OpenStore(filepath.Join(dataDirectory, "qpush.db"))
	if err != nil {
		logger.Error("打开数据库失败", "error", err)
		os.Exit(1)
	}

	qqClient := NewQQClient()
	onboardClient := NewOnboardClient()
	service := NewService(store, qqClient, onboardClient, logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := service.Start(ctx); err != nil {
		logger.Error("启动 qpush 失败", "error", err)
		_ = store.Close()
		os.Exit(1)
	}

	webServer, err := NewServer(service, logger)
	if err != nil {
		logger.Error("初始化网页服务失败", "error", err)
		service.Stop()
		_ = store.Close()
		os.Exit(1)
	}

	httpServer := &http.Server{
		Addr:              listenAddress,
		Handler:           webServer.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	serverErrors := make(chan error, 1)
	go func() {
		logger.Info("qpush 已启动", "addr", listenAddress, "data_dir", dataDirectory, "version", Version)
		serverErrors <- httpServer.ListenAndServe()
	}()

	select {
	case err := <-serverErrors:
		if !errors.Is(err, http.ErrServerClosed) {
			logger.Error("HTTP 服务异常退出", "error", err)
			service.Stop()
			_ = store.Close()
			os.Exit(1)
		}
	case <-ctx.Done():
		logger.Info("收到退出信号，正在关闭")
		shutdownContext, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
		_ = httpServer.Shutdown(shutdownContext)
		cancelShutdown()
		service.Stop()
		if err := store.Close(); err != nil {
			logger.Warn("关闭数据库失败", "error", err)
		}
	}
}
