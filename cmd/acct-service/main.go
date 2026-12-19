// Command acct-service is the Accounting backend of ALIR (Accounting & Finance, Phase 0 + 1 + 1B): the books of each
// legal entity, journals and the posting engine, periods and closing, reports, and the accounting events of the
// modules. Masters live in Portal Master; who calls comes from the Authentication service's token.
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
	_ "time/tzdata" // Asia/Jakarta also on hosts without a zoneinfo database (Windows)

	"alir.local/acct-service/internal/ff"
	"alir.local/acct-service/internal/ledger"
	"alir.local/acct-service/internal/platform/access"
	"alir.local/acct-service/internal/platform/config"
	"alir.local/acct-service/internal/platform/database"
	"alir.local/acct-service/internal/platform/httpx"
	"alir.local/acct-service/internal/platform/httpx/reqid"
	"alir.local/acct-service/internal/pm"
	"alir.local/acct-service/internal/svctoken"
)

func main() {
	if err := run(); err != nil {
		slog.Error("acct-service stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	var level slog.Level
	_ = level.UnmarshalText([]byte(cfg.LogLevel))
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level})))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := database.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer db.Pool.Close()
	if err := db.RequireRLS(ctx); err != nil {
		return err
	}

	hc := &http.Client{Timeout: 10 * time.Second}
	tokens := &svctoken.Source{AuthURL: cfg.AuthURL, Secret: cfg.ServiceSecret, HTTP: hc}
	svc := &ledger.Service{DB: db, PM: pm.Client{Base: cfg.PMURL, HTTP: hc, Tokens: tokens}}
	summary := ff.Client{Base: cfg.FFURL, HTTP: hc, Tokens: tokens}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_ = httpx.JSON(w, 200, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if err := db.Pool.Ping(r.Context()); err != nil {
			_ = httpx.JSON(w, http.StatusServiceUnavailable, map[string]string{"status": "database unavailable"})
			return
		}
		_ = httpx.JSON(w, 200, map[string]string{"status": "ready"})
	})
	ledger.Routes(mux, svc, summary)

	caller := (&access.JWT{JWKSURL: cfg.JWKSURL, Issuer: cfg.AuthIssuer, Client: &http.Client{Timeout: 5 * time.Second}}).Middleware
	if cfg.AuthMode == "default-user" {
		slog.Warn("ACCT_AUTH_MODE=default-user: every request has full access (development only)")
		caller = access.DefaultUser(cfg.DefaultUserID, cfg.DefaultUser, cfg.DefaultTenantID)
	}
	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           httpx.Chain(mux, reqid.Middleware, httpx.Gzip, httpx.Recover, httpx.Logging, httpx.JSONErrors, caller, db.TenantScope(access.TenantOf), db.RememberActor(access.ActorOf)),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	if os.Getenv("ACCT_WORKERS") != "off" {
		go workers(ctx, db, svc, summary)
	}
	errc := make(chan error, 1)
	go func() {
		slog.Info("acct-service listening", "port", cfg.Port, "auth_mode", cfg.AuthMode, "pm", cfg.PMURL)
		errc <- srv.ListenAndServe()
	}()
	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		slog.Info("shutting down")
		shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shut)
	}
	return nil
}

// workers run the background work of every company with books: recurring journals and auto-reversals every ten
// minutes, and once a day yesterday's completeness check against Freight Forwarding.
func workers(ctx context.Context, db *database.DB, svc *ledger.Service, sr ledger.SummaryReader) {
	tick := time.NewTicker(10 * time.Minute)
	defer tick.Stop()
	lastCheck := ""
	run := func() {
		tenants, err := db.Tenants(ctx)
		if err != nil {
			slog.Warn("workers: tenants", "err", err)
			return
		}
		yesterday := ledger.Today(time.Now()).AddDate(0, 0, -1).Format("2006-01-02")
		for _, tid := range tenants {
			if err := db.InTenant(ctx, tid, func(ctx context.Context) error { return svc.RunDue(ctx, tid) }); err != nil {
				slog.Warn("workers: due journals", "tenant", tid, "err", err)
			}
			if lastCheck != yesterday {
				if err := db.InTenant(ctx, tid, func(ctx context.Context) error {
					_, err := svc.CompletenessFor(ctx, tid, sr, "ff", yesterday, yesterday)
					return err
				}); err != nil {
					slog.Warn("workers: completeness", "tenant", tid, "err", err)
				}
			}
		}
		lastCheck = yesterday
	}
	select {
	case <-time.After(30 * time.Second):
	case <-ctx.Done():
		return
	}
	run()
	for {
		select {
		case <-tick.C:
			run()
		case <-ctx.Done():
			return
		}
	}
}
