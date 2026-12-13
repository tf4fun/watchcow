package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"watchcow/internal/cgi"
	"watchcow/internal/docker"
	"watchcow/internal/eventlog"
	"watchcow/internal/server"
)

// fallbackSocketPath is used when TRIM_PKGVAR is not set
const fallbackSocketPath = "/tmp/watchcow/watchcow.sock"

// getEventLogPath returns where the run log is persisted so it survives restarts.
// isTerminal reports whether f is an interactive terminal.
func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// getEventLogDir returns where the run log keeps its segment files. The
// single log file of earlier versions is deleted; the run log is not worth
// migrating.
func getEventLogDir() string {
	base := "/tmp/watchcow"
	if pkgVar := os.Getenv("TRIM_PKGVAR"); pkgVar != "" {
		base = pkgVar
	}
	old := filepath.Join(base, "events.jsonl")
	os.Remove(old)
	os.Remove(old + ".1")
	return filepath.Join(base, "logs")
}

// getDefaultSocketPath returns socket path based on environment
func getDefaultSocketPath() string {
	if pkgVar := os.Getenv("TRIM_PKGVAR"); pkgVar != "" {
		return filepath.Join(pkgVar, "watchcow.sock")
	}
	return fallbackSocketPath
}

func main() {
	// Define flags
	mode := flag.String("mode", "server", "Run mode: server or cgi")
	socketPath := flag.String("socket", "", "Unix socket path (default: $TRIM_PKGVAR/watchcow.sock or /tmp/watchcow/watchcow.sock)")
	debug := flag.Bool("debug", false, "Enable debug mode")
	flag.Parse()

	// Use default socket path if not specified
	actualSocketPath := *socketPath
	if actualSocketPath == "" {
		actualSocketPath = getDefaultSocketPath()
	}

	switch *mode {
	case "server":
		runServerMode(actualSocketPath, *debug)
	case "cgi":
		runCGIMode(actualSocketPath)
	default:
		fmt.Fprintf(os.Stderr, "Unknown mode: %s (use 'server' or 'cgi')\n", *mode)
		os.Exit(1)
	}
}

// runCGIMode handles CGI requests by proxying to Unix socket server
func runCGIMode(socketPath string) {
	cgi.RunCGI(socketPath)
}

// runServerMode runs the Docker monitoring daemon with HTTP server
func runServerMode(socketPath string, debug bool) {
	// Configure slog
	var logLevel slog.Level
	if debug {
		logLevel = slog.LevelDebug
	} else {
		logLevel = slog.LevelInfo
	}

	opts := &slog.HandlerOptions{
		Level: logLevel,
	}
	// Every log record goes to the run log shown on the dashboard's log
	// page. It is echoed to the console only when one is attached (e.g. a
	// manual run over SSH); under fnOS stdout is not a file, so nothing is
	// written twice.
	eventStore := eventlog.NewStore(getEventLogDir())
	defer eventStore.Close()
	console := io.Discard
	if isTerminal(os.Stdout) {
		console = os.Stdout
	}
	logHandler := eventlog.NewHandler(slog.NewTextHandler(console, opts), eventStore)
	logger := slog.New(logHandler)
	slog.SetDefault(logger)

	slog.Info("WatchCow 正在启动：为 Docker 容器生成 fnOS 应用")

	// Create context with signal handling
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Handle shutdown signals
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	// Step 1: Create Docker monitor first
	monitor, err := docker.NewMonitor()
	if err != nil {
		slog.Error("创建 Docker 监控失败", "error", err)
		os.Exit(1)
	}

	// Step 2: Create dashboard storage and connect to monitor
	dashboardStorage, err := server.NewDashboardStorage()
	if err != nil {
		slog.Error("创建配置存储失败", "error", err)
		os.Exit(1)
	}

	// Connect storage to monitor for config lookup
	monitor.SetConfigProvider(dashboardStorage)

	// Step 3: Create HTTP handlers and router
	dashboardHandler, err := server.NewDashboardHandler(dashboardStorage, monitor, monitor,
		server.WithEventLog(eventStore, logger))
	if err != nil {
		slog.Error("创建配置面板失败", "error", err)
		os.Exit(1)
	}

	redirectHandler := server.NewRedirectHandler(dashboardHandler.ResolveRedirectApp)
	router := server.NewRouter(redirectHandler, dashboardHandler)

	// Step 4: Create server with monitor injected
	srv := server.New(socketPath, router, monitor)

	// Step 4: Start server (which will start monitor after socket is ready)
	go func() {
		if err := srv.Start(ctx); err != nil {
			slog.Error("服务出错", "error", err)
			cancel()
		}
	}()

	// Wait for server to be ready
	<-srv.Ready()

	slog.Info("监控已启动")
	// One entry instead of several console lines, so the run log stays tidy.
	slog.Info("为容器添加 Docker 标签即可生成 fnOS 应用，也可以在配置面板中配置",
		"labels", `watchcow.enable="true" watchcow.display_name="应用名称" watchcow.service_port="8080"`)

	// Wait for shutdown signal
	<-sigChan
	slog.Info("正在关闭...")

	// Stop server (which stops monitor too)
	srv.Stop(context.Background())
}
