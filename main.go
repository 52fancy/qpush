// Command qpush is a single-user QQ push gateway.
//
// Automation tasks POST {"title":"...","body":"..."} to /notific. qpush lays the
// message out as plain text and forwards it to the bound QQ user with msg_type=0.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type runtimeOptions struct {
	Addr     string
	DataDir  string
	CertFile string
	KeyFile  string
}

func printUsage(writer io.Writer) {
	fmt.Fprintln(writer, "qpush - 单用户 QQ 推送网关")
	fmt.Fprintln(writer)
	fmt.Fprintln(writer, "用法：")
	fmt.Fprintln(writer, "  qpush [参数]")
	fmt.Fprintln(writer)
	fmt.Fprintln(writer, "参数：")
	fmt.Fprintln(writer, "  -addr string   监听地址（默认 127.0.0.1:8080）；提供 cert 和 key 时该端口直接启用 HTTPS")
	fmt.Fprintln(writer, "  -data string   数据目录（默认 ./data）")
	fmt.Fprintln(writer, "  -cert string   HTTPS 证书 PEM 文件")
	fmt.Fprintln(writer, "  -key string    HTTPS 私钥 PEM 文件")
	fmt.Fprintln(writer, "  -h, -help      显示帮助")
	fmt.Fprintln(writer)
	fmt.Fprintln(writer, "示例：")
	fmt.Fprintln(writer, "  qpush -addr 0.0.0.0:8080 -data ./data")
	fmt.Fprintln(writer, "  qpush -addr 0.0.0.0:8443 -cert cert.pem -key key.pem")
}

func parseOptions(arguments []string) (runtimeOptions, error) {
	options := runtimeOptions{}
	flags := flag.NewFlagSet("qpush", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Usage = func() {}
	flags.StringVar(&options.Addr, "addr", "127.0.0.1:8080", "监听地址")
	flags.StringVar(&options.DataDir, "data", "./data", "数据目录")
	flags.StringVar(&options.CertFile, "cert", "", "HTTPS 证书文件")
	flags.StringVar(&options.KeyFile, "key", "", "HTTPS 私钥文件")
	if err := flags.Parse(arguments); err != nil {
		return options, err
	}
	if remaining := flags.Args(); len(remaining) > 0 {
		return options, fmt.Errorf("无法识别的参数 %q（请使用 -addr、-data、-cert、-key）", remaining[0])
	}

	options.Addr = strings.TrimSpace(options.Addr)
	options.DataDir = strings.TrimSpace(options.DataDir)
	options.CertFile = strings.TrimSpace(options.CertFile)
	options.KeyFile = strings.TrimSpace(options.KeyFile)

	switch {
	case options.Addr == "":
		return options, errors.New("监听地址不能为空")
	case options.DataDir == "":
		return options, errors.New("数据目录不能为空")
	case (options.CertFile == "") != (options.KeyFile == ""):
		return options, errors.New("HTTPS 需要同时提供 cert 和 key")
	}
	return options, nil
}

func main() {
	options, err := parseOptions(os.Args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(os.Stdout)
			return
		}
		fmt.Fprintf(os.Stderr, "参数错误：%v\n\n", err)
		printUsage(os.Stderr)
		os.Exit(2)
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	store, err := OpenStore(filepath.Join(options.DataDir, "qpush.db"))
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
		Addr:              options.Addr,
		Handler:           webServer.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	useHTTPS := options.CertFile != ""
	if useHTTPS {
		certificate, err := tls.LoadX509KeyPair(options.CertFile, options.KeyFile)
		if err != nil {
			logger.Error("加载 HTTPS 证书失败", "cert", options.CertFile, "key", options.KeyFile, "error", err)
			service.Stop()
			_ = store.Close()
			os.Exit(1)
		}
		httpServer.TLSConfig = &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{certificate},
		}
	}

	serverErrors := make(chan error, 1)
	go func() {
		scheme := "http"
		if useHTTPS {
			scheme = "https"
		}
		logger.Info("qpush 已启动", "scheme", scheme, "addr", options.Addr, "data", options.DataDir, "version", Version)
		if useHTTPS {
			serverErrors <- httpServer.ListenAndServeTLS("", "")
		} else {
			serverErrors <- httpServer.ListenAndServe()
		}
	}()

	select {
	case err := <-serverErrors:
		if !errors.Is(err, http.ErrServerClosed) {
			logger.Error("服务异常退出", "error", err)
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
