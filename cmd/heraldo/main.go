// Heraldo sends your Google Tasks and Calendar reminders to WhatsApp.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
	_ "time/tzdata" // timezones work even in images without tzdata

	"go.mau.fi/whatsmeow/store/sqlstore"

	"github.com/netbug94/heraldo-go/internal/clock"
	"github.com/netbug94/heraldo-go/internal/config"
	"github.com/netbug94/heraldo-go/internal/google"
	"github.com/netbug94/heraldo-go/internal/logbuf"
	"github.com/netbug94/heraldo-go/internal/reminders"
	"github.com/netbug94/heraldo-go/internal/settings"
	"github.com/netbug94/heraldo-go/internal/store"
	"github.com/netbug94/heraldo-go/internal/web"
	"github.com/netbug94/heraldo-go/internal/whatsapp"
)

var version = "dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck())
	}
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		fmt.Println("heraldo", version)
		return
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "heraldo:", err)
		os.Exit(1)
	}
}

// healthcheck is used by Docker: it asks the running server if it is alive.
func healthcheck() int {
	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	if addr[0] == ':' {
		addr = "127.0.0.1" + addr
	}
	c := http.Client{Timeout: 5 * time.Second}
	resp, err := c.Get("http://" + addr + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("configuration problems:\n%w", err)
	}

	level := slog.LevelInfo
	switch cfg.LogLevel {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	// Logs go to stdout (docker logs) and to a buffer for the Logs tab.
	logs := logbuf.New(500)
	log := slog.New(logbuf.NewHandler(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level}), logs))
	log.Info("Heraldo starting", "version", version)
	for _, w := range cfg.Warnings {
		log.Warn("setting problem: " + w)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return fmt.Errorf("create data folder: %w", err)
	}
	st, err := store.Open(ctx, filepath.Join(cfg.DataDir, "heraldo.db"))
	if err != nil {
		return err
	}
	defer st.Close()

	container := sqlstore.NewWithDB(st.DB, store.Dialect, nil)
	if err := container.Upgrade(ctx); err != nil {
		return fmt.Errorf("prepare WhatsApp tables: %w", err)
	}

	g, err := google.New(ctx, cfg.GoogleCredentials, cfg.GoogleRedirectURL, st, log.With("module", "google"))
	if err != nil {
		return err
	}

	wa := whatsapp.New(container, cfg.RecipientPhone, cfg.SenderPhone, st, log.With("module", "whatsapp"))
	if err := wa.Start(ctx); err != nil {
		return err
	}
	defer wa.Stop()

	envSettings := settings.Values{
		Settings: reminders.Settings{
			AllDayTime:    cfg.AllDayTime,
			SummaryTime:   cfg.SummaryTime,
			HeartbeatTime: cfg.HeartbeatTime,
		},
		Timezone: cfg.Timezone.String(),
	}
	effective, _, err := settings.Effective(ctx, st, envSettings)
	if err != nil {
		return fmt.Errorf("load saved settings: %w", err)
	}
	tz := clock.NewTimezone(effective.Location(), settings.Source(effective, envSettings))
	log.Info("timezone", "zone", effective.Timezone, "from", settings.Source(effective, envSettings))
	eng := reminders.NewEngine(effective.Settings, st, g, wa, tz, log.With("module", "reminders"))
	engineDone := make(chan struct{})
	go func() {
		defer close(engineDone)
		eng.Run(ctx, cfg.SyncInterval, 20*time.Second)
	}()
	// Let the engine finish what it is doing before the database closes.
	defer func() {
		select {
		case <-engineDone:
		case <-time.After(15 * time.Second):
		}
	}()

	srv, err := web.New(ctx, cfg, st, eng, wa, g, tz, envSettings, logs, log.With("module", "web"))
	if err != nil {
		return err
	}
	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      3 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
	errc := make(chan error, 1)
	go func() {
		log.Info("dashboard listening", "addr", cfg.ListenAddr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()

	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case err := <-errc:
		return fmt.Errorf("dashboard server: %w", err)
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return httpSrv.Shutdown(shutdownCtx)
}
