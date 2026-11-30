// Command gateway serves the API.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Pranitshetty12/llm-gateway/internal/cache"
	"github.com/Pranitshetty12/llm-gateway/internal/config"
	"github.com/Pranitshetty12/llm-gateway/internal/httpapi"
	"github.com/Pranitshetty12/llm-gateway/internal/ids"
	"github.com/Pranitshetty12/llm-gateway/internal/ledger"
	"github.com/Pranitshetty12/llm-gateway/internal/limits"
	"github.com/Pranitshetty12/llm-gateway/internal/naive"
	"github.com/Pranitshetty12/llm-gateway/internal/obs"
	"github.com/Pranitshetty12/llm-gateway/internal/provider"
	"github.com/Pranitshetty12/llm-gateway/internal/router"
	"github.com/Pranitshetty12/llm-gateway/internal/store"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("fatal", "err", err.Error())
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx := context.Background()
	pool, err := store.Open(ctx, cfg.DatabaseURL, cfg.DBConns)
	if err != nil {
		return err
	}
	defer pool.Close()
	lim, err := limits.New(cfg.RedisURL)
	if err != nil {
		return err
	}
	// Liveness must not queue behind request traffic: a starved heartbeat makes
	// a healthy gateway look dead and its requests get taken over.
	ctlPool, err := store.Open(ctx, cfg.DatabaseURL, 3)
	if err != nil {
		return err
	}
	defer ctlPool.Close()
	led := &ledger.Ledger{Pool: pool, Gateway: ids.New()}
	ctl := &ledger.Ledger{Pool: ctlPool, Gateway: led.Gateway}
	if err := ctl.Heartbeat(ctx, cfg.Name, nil, 0); err != nil {
		return errors.New("database is not reachable or not migrated")
	}
	cat, err := router.NewCatalog(ctx, pool)
	if err != nil {
		return err
	}
	guard := provider.Guard{Allow: cfg.AllowHosts}
	srv := &httpapi.Server{Cfg: cfg, Pool: pool, Ledger: led, Budget: led, Limiter: lim, Cache: &cache.Cache{RDB: lim.RDB, TTL: cfg.CacheTTL}, Catalog: cat,
		Health: router.NewHealth(cfg.BreakerFailures, cfg.BreakerCooldown), Client: guard.Client(cfg.ProviderConns), Guard: guard, Log: log}
	if cfg.NaiveBudget {
		log.Warn("UNSAFE naive budget baseline is active")
		srv.Budget = &naive.Budget{Pool: pool}
	}
	srv.Init()
	if cfg.DemoControls {
		log.Warn("demo failure controls are enabled; never do this outside a local demo")
	}
	if cfg.MetricsAddr != "" {
		obs.Serve(cfg.MetricsAddr, pool, srv.InFlight)
	}
	stopTracing, err := obs.Tracing(ctx, cfg.Name)
	if err != nil {
		return err
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		stopTracing(c)
	}()

	loops, stopLoops := context.WithCancel(ctx)
	defer stopLoops()
	go every(loops, cfg.Heartbeat, func(c context.Context) {
		if err := ctl.Heartbeat(c, cfg.Name, srv.HealthJSON(), srv.InFlight()); err != nil {
			log.Warn("heartbeat failed")
		}
	})
	go every(loops, 2*time.Second, func(c context.Context) {
		if err := cat.Refresh(c); err != nil {
			log.Warn("catalog refresh failed; keeping the last snapshot")
		}
	})
	go every(loops, cfg.DeadAfter/3, func(c context.Context) {
		rel, unk, err := ctl.Recover(c, cfg.DeadAfter, cfg.SentMax)
		if err != nil {
			log.Warn("recovery failed")
		} else if rel+unk > 0 {
			log.Info("recovered attempts", "released", rel, "unknown", unk)
		}
	})

	hs := &http.Server{Addr: cfg.ListenAddr, Handler: srv.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	errc := make(chan error, 1)
	go func() { errc <- hs.ListenAndServe() }()
	log.Info("gateway listening", "addr", cfg.ListenAddr, "name", cfg.Name, "id", led.Gateway)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	select {
	case err := <-errc:
		return err
	case <-sig:
	}
	// Drain: refuse new work, let streams finish until the deadline, then end
	// them with an error event and wait for their ledger writes.
	log.Info("draining")
	srv.Drain()
	dctx, cancel := context.WithTimeout(ctx, cfg.DrainTimeout)
	defer cancel()
	if hs.Shutdown(dctx) != nil {
		srv.CancelActive()
		c2, cancel2 := context.WithTimeout(ctx, 10*time.Second)
		defer cancel2()
		hs.Shutdown(c2)
	}
	if !srv.WaitBackground(10 * time.Second) {
		log.Error("some ledger writes did not finish; their money stays held")
	}
	stopLoops()
	c3, cancel3 := context.WithTimeout(ctx, 3*time.Second)
	defer cancel3()
	return ctl.Stop(c3)
}

// every runs f with a timeout on each tick until ctx ends.
func every(ctx context.Context, d time.Duration, f func(context.Context)) {
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c, cancel := context.WithTimeout(ctx, 5*time.Second)
			f(c)
			cancel()
		}
	}
}
