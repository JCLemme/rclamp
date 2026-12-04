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
	"arclamp/internal/artnet"
	"arclamp/internal/auth"
	"arclamp/internal/broadcast"
	"arclamp/internal/dmx"
	"arclamp/internal/radios"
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
	tokenKey := fs.String("token-key", "token.key", "token registry signing key (root-owned; boot error if missing)")
	preludePath := fs.String("prelude", "prelude.js", "prelude JS injected into shaders")
	preludeURLPath := fs.String("prelude-url", "prelude-url.js", "JS prepended after the prelude; missing file = skipped (URL/URLSearchParams are built into the sandbox now)")
	sandboxBin := fs.String("sandbox", "sandbox", "sandbox binary path")
	addr := fs.String("addr", ":8080", "HTTP listen address")
	devToken := fs.String("dev-token", "", "in-memory dev token escape hatch")
	dryRun := fs.Bool("dry-run", false, "simulation only: log states; no ws sink, no radio broadcast")
	radiosPath := fs.String("radios", "radios.json", "radio deployment config")
	dmxPath := fs.String("dmx", "", "DMX deployment config (empty = no DMX output; ignored in --dry-run)")
	auditPath := fs.String("audit", "audit.log", "audit log path (empty = stdout)")
	authPath := fs.String("auth", "", "auth config (CORS allowlist); missing = permissive")
	fs.Parse(args)

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	cfg, err := state.LoadConfig(*configPath)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	configRaw, _ := os.ReadFile(*configPath)
	authCfg, err := auth.LoadFile(*authPath)
	if err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	// Service tokens are the credential source (§3.2): an in-memory registry
	// keyed by sha256, each entry integrity-signed with the external key so
	// claim edits without the key fail closed. The store verifies and
	// mints/revokes (in-process persistence, no SIGHUP needed for API minting).
	store, err := auth.NewTokenStore(*tokensPath, *tokenKey)
	if err != nil {
		return fmt.Errorf("tokens: %w", err)
	}
	verifiers := auth.Any{store}
	if *devToken != "" {
		verifiers = append(verifiers, &auth.DevProvider{Name: "dev", Token: *devToken})
	}
	var verifier auth.Verifier = verifiers

	// The prelude string is the composed prelude + an optional second file
	// (-prelude-url, once the URL/URLSearchParams bundle, which the sandbox
	// now has built in), both re-read together on SIGHUP. §5.6.
	var preludeMu sync.RWMutex
	prelude := loadPrelude(*preludePath) + "\n" + loadPrelude(*preludeURLPath)
	preludeSrc := func() string {
		preludeMu.RLock()
		defer preludeMu.RUnlock()
		return prelude
	}

	mgr := scene.New(cfg, configRaw, *sandboxBin, preludeSrc, logger)

	// Sinks. The WS stream is the product surface; the LogSink full-scene JSON
	// dump is a dry-run diagnostic only — live mode already serves the same
	// states on demand over WS, and a 100 Hz dump into journald would cost
	// real hot-path work for nothing. Dry-run builds no radio implementation
	// (§6.4, §10).
	wsSink := sink.NewWebSocketSink(mgr.Layout(), logger)
	mgr.RegisterSink(wsSink)
	var orch *broadcast.Broadcaster
	if *dryRun {
		mgr.RegisterSink(sink.NewLogSink(os.Stdout))
	} else {
		rcfg, err := radios.Load(*radiosPath)
		if err != nil {
			return fmt.Errorf("radios: %w", err)
		}
		orch = broadcast.New(rcfg.BuildStations())
		orch.DiscoverGlobs = rcfg.DiscoveryGlobs()
		mgr.RegisterSink(sink.NewRadioSink(orch, logger))
	}

	// DMX is additive and opt-in: a separate deployment config, no dependency
	// on radios.json, and no hardware path in dry-run.
	var dmxHub *dmx.Hub
	if !*dryRun && *dmxPath != "" {
		dcfg, err := dmx.Load(*dmxPath, mgr.Layout())
		if err != nil {
			return fmt.Errorf("dmx: %w", err)
		}
		outs, err := buildDMXOutputs(dcfg)
		if err != nil {
			return fmt.Errorf("dmx: %w", err)
		}
		dmxHub = dmx.NewHub(outs, logger)
		mgr.RegisterSink(sink.NewDMXSink(dmx.NewRouter(dcfg), dmxHub))
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if orch != nil {
		orch.Start(ctx)
	}
	if dmxHub != nil {
		dmxHub.Start(ctx)
	}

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
			if err := store.Reload(); err != nil {
				logger.Error("reload tokens", "err", err)
			}
			preludeMu.Lock()
			prelude = loadPrelude(*preludePath) + "\n" + loadPrelude(*preludeURLPath)
			preludeMu.Unlock()
			mgr.RestartAll() // sandboxes restart so every shader sees the new prelude (§5.6)
			logger.Info("reloaded service tokens and prelude")
		}
	}()

	var auditOut io.Writer = os.Stdout
	if *auditPath != "" {
		if f, err := os.OpenFile(*auditPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			defer f.Close()
			auditOut = f
		}
	}

	opts := []api.Option{}
	if *dryRun {
		opts = append(opts, api.WithDryRun())
	} else {
		opts = append(opts, api.WithRadioHealth(func() []api.RadioHealth {
			stats := orch.Stats()
			out := make([]api.RadioHealth, 0, len(stats))
			for _, st := range stats {
				out = append(out, api.RadioHealth{
					Name: st.Name, Connected: st.Connected, Port: st.Port,
					Channel: st.Channel, Rate: uint8(st.Rate), PPS: st.PPS, Drain: st.Drain,
					QDepth: st.QDepth, TxTotal: st.TxTotal, Dropped: st.Dropped,
					TxErr: st.TxErr, TxFail: st.TxFail, LatAvgUS: st.LatAvgUS, LatMaxUS: st.LatMaxUS,
					ArrMinUS: st.ArrMinUS, ArrMaxUS: st.ArrMaxUS, ArrAvgUS: st.ArrAvgUS,
					TxDoneMinUS: st.TxDoneMinUS, TxDoneAvgUS: st.TxDoneAvgUS,
					TxDoneMaxUS: st.TxDoneMaxUS, WaitMaxUS: st.WaitMaxUS,
					TxPauses: st.TxPauses,
				})
			}
			return out
		}))
	}
	srv := api.New(mgr, cfg, verifier, store, wsSink, logger, *sandboxBin, preludeSrc, auditOut, authCfg.CorsAllowedOrigins, opts...)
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
	if orch != nil {
		orch.Stop()
	}
	if dmxHub != nil {
		dmxHub.Stop()
	}
	<-runDone // wait for sandbox teardown and websocket hub close (§8.4)
	return nil
}

// buildDMXOutputs constructs the configured senders. dmx.Load has already
// validated every output's protocol and universe addresses; a second transport
// gets its constructor here. On failure, senders already built are closed.
func buildDMXOutputs(cfg *dmx.Config) ([]*dmx.Output, error) {
	var outs []*dmx.Output
	closeAll := func() {
		for _, o := range outs {
			_ = o.Sender.Close()
		}
	}
	for _, oc := range cfg.Outputs {
		universes := make(map[string]dmx.ArtNetUniverse, len(oc.Universes))
		for _, name := range oc.Universes {
			universes[name] = *cfg.Universes[name].ArtNet
		}
		s, err := artnet.NewSender(oc.Target, universes)
		if err != nil {
			closeAll()
			return nil, fmt.Errorf("output %q: %w", oc.Name, err)
		}
		outs = append(outs, &dmx.Output{
			Name:      oc.Name,
			Universes: oc.Universes,
			Refresh:   oc.Refresh(),
			Sender:    s,
		})
	}
	return outs, nil
}

func loadPrelude(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}
