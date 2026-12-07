package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/kayabetul744/sosyal-akis-api/internal/httpapi"
	"github.com/kayabetul744/sosyal-akis-api/internal/postgres"
	"github.com/kayabetul744/sosyal-akis-api/internal/rediscache"
	"github.com/kayabetul744/sosyal-akis-api/internal/service"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("servis durdu", "hata", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	repo, err := postgres.Open(ctx, env("DATABASE_URL", "postgres://akis:akis@localhost:5432/akis"))
	if err != nil {
		return err
	}
	defer repo.Pool.Close()

	// Redis yavaşlarsa istek beklemesin: kısa süre, ardından veritabanına geçiş.
	rdb := redis.NewClient(&redis.Options{
		Addr:        env("REDIS_ADDR", "localhost:6379"),
		DialTimeout: 300 * time.Millisecond, ReadTimeout: 300 * time.Millisecond, MaxRetries: 1,
	})
	defer rdb.Close()

	size := envInt("FEED_CACHE_SIZE", 500)
	cache := rediscache.New(rdb, size, 10*time.Minute)
	feed := service.NewFeed(repo, cache, log, envInt("FANOUT_LIMIT", 1000), size)

	srv := &http.Server{
		Addr:              ":" + env("PORT", "8080"),
		Handler:           httpapi.New(feed, repo.Pool.Ping, log, env("ALLOW_CACHE_BYPASS", "") == "1"),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
	}
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	log.Info("servis hazır", "adres", srv.Addr)

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	// Yeni istek alma, süren istekleri bitir.
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func envInt(name string, fallback int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n > 0 {
		return n
	}
	return fallback
}
