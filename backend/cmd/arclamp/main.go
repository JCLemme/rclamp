// Command arclamp is the orchestrator: it owns the HTTP API, the scene graph,
// the roomtone shader, and the sinks, and spawns a sandbox per user shader
// (§1). It never links V8 (only cmd/sandbox does).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"arclamp/internal/api"
	"arclamp/internal/auth"
	"arclamp/internal/scene"
	"arclamp/internal/sink"
	"arclamp/internal/state"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "arclamp:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) > 0 && args[0] == "token" {
		return runToken(args[1:])
	}

	fs := flag.NewFlagSet("arclamp", flag.ExitOnError)
	configPath := fs.String("config", "lights.json", "lights config file")
	tokensPath := fs.String("tokens", "service_tokens.json", "service token registry")
	preludePath := fs.String("prelude", "prelude.js", "prelude JS injected into shaders")
	sandboxBin := fs.String("sandbox", "sandbox", "sandbox binary path")
	addr := fs.String("addr", ":8080", "HTTP listen address")
	devToken := fs.String("dev-token", "", "in-memory dev token escape hatch")
	dryRun := fs.Bool("dry-run", false, "log states only; skip ws/transmitter sinks")
	fs.Parse(args)

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	cfg, err := state.LoadConfig(*configPath)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	configRaw, _ := os.ReadFile(*configPath)
	svc, err := auth.NewServiceProvider(*tokensPath)
	if err != nil {
		return fmt.Errorf("tokens: %w", err)
	}
	verifiers := auth.Any{svc}
	if *devToken != "" {
		verifiers = append(verifiers, &auth.DevProvider{Name: "dev", Token: *devToken})
	}
	var verifier auth.Verifier = verifiers

	var preludeMu sync.RWMutex
	prelude := loadPrelude(*preludePath)
	preludeSrc := func() string {
		preludeMu.RLock()
		defer preludeMu.RUnlock()
		return prelude
	}

	mgr := scene.New(cfg, configRaw, *sandboxBin, preludeSrc, logger)

	// Sinks: log always; ws + transmitter unless --dry-run (§9).
	mgr.RegisterSink(sink.NewLogSink(os.Stdout))
	wsSink := sink.NewWebSocketSink(mgr.Layout(), logger)
	if !*dryRun {
		mgr.RegisterSink(wsSink)
		mgr.RegisterSink(sink.NewTransmitterSink(&sink.LogTransmitter{W: os.Stdout}, logger))
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	runDone := make(chan struct{})
	go func() {
		mgr.Run(ctx)
		close(runDone)
	}()

	// SIGHUP reloads service tokens and prelude (§3.2, §5.6).
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	go func() {
		for range hup {
			if err := svc.Reload(); err != nil {
				logger.Error("reload tokens", "err", err)
			}
			preludeMu.Lock()
			prelude = loadPrelude(*preludePath)
			preludeMu.Unlock()
			mgr.RestartAll() // sandboxes restart so every shader sees the new prelude (§5.6)
			logger.Info("reloaded service tokens and prelude")
		}
	}()

	var auditOut io.Writer = os.Stdout
	if f, err := os.OpenFile("audit.log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		defer f.Close()
		auditOut = f
	}

	srv := api.New(mgr, cfg, verifier, wsSink, logger, *sandboxBin, preludeSrc, auditOut, cfg.CorsAllowedOrigins)
	httpSrv := &http.Server{Addr: *addr, Handler: srv.Handler()}
	go func() {
		logger.Info("listening", "addr", *addr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("http", "err", err)
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutCtx)
	<-runDone // wait for sandbox teardown and websocket hub close (§8.4)
	return nil
}

func loadPrelude(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}
