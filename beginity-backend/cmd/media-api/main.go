// Command media-api is the media control plane: it issues resumable upload
// sessions and presigned part URLs, completes uploads, and serves signed HLS
// playlists. Media bytes go directly between clients and object storage.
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

	"github.com/beginity/backend/internal/grant"
	"github.com/beginity/backend/internal/media"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	env, err := media.LoadEnv()
	if err != nil {
		log.Error("invalid configuration", "error", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	startCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	pcfg, err := pgxpool.ParseConfig(env.DatabaseURL)
	if err != nil {
		log.Error("database configuration invalid")
		os.Exit(1)
	}
	pcfg.MaxConns = 32
	db, err := pgxpool.NewWithConfig(startCtx, pcfg)
	if err != nil || db.Ping(startCtx) != nil {
		log.Error("database unavailable")
		os.Exit(1)
	}
	defer db.Close()
	ropt, err := redis.ParseURL(env.RedisURL)
	if err != nil {
		log.Error("redis configuration invalid")
		os.Exit(1)
	}
	rdb := redis.NewClient(ropt)
	defer rdb.Close()
	if err := rdb.Ping(startCtx).Err(); err != nil {
		log.Error("redis unavailable")
		os.Exit(1)
	}
	store, err := media.NewS3Store(env.S3)
	if err != nil {
		log.Error("object storage configuration invalid", "error", err)
		os.Exit(1)
	}
	verifier, err := grant.NewVerifier(env.GrantKeys)
	if err != nil {
		log.Error("grant keys invalid", "error", err)
		os.Exit(1)
	}
	metrics := media.NewMetrics()
	svc, err := media.NewService(db, store, verifier, media.NewRedisLimiter(rdb), env.Service, metrics, log)
	if err != nil {
		log.Error("service configuration invalid", "error", err)
		os.Exit(1)
	}
	receipts, err := grant.NewSignerFor(env.ReceiptKeyID, env.ReceiptKey, grant.ReceiptIssuer, grant.ReceiptAudience)
	if err != nil {
		log.Error("receipt key invalid", "error", err)
		os.Exit(1)
	}
	svc.WithReceipts(receipts)
	api := &media.API{Svc: svc, Log: log, Metrics: metrics, Origins: env.Origins, Ready: func(ctx context.Context) error {
		if err := db.Ping(ctx); err != nil {
			return err
		}
		return rdb.Ping(ctx).Err()
	}}

	srv := &http.Server{
		Addr: env.HTTPAddr, Handler: api.Handler(),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second,
		IdleTimeout: 120 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	metricsSrv := &http.Server{Addr: env.MetricsAddr, Handler: metrics.Handler(), ReadHeaderTimeout: 5 * time.Second}
	errs := make(chan error, 2)
	go func() { errs <- srv.ListenAndServe() }()
	go func() { errs <- metricsSrv.ListenAndServe() }()
	log.Info("media-api listening", "addr", env.HTTPAddr, "metrics", env.MetricsAddr, "delivery", env.Service.DeliveryMode)
	select {
	case <-ctx.Done():
	case err := <-errs:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Error("server stopped", "error", err)
		}
	}
	shut, cancelShut := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelShut()
	_ = srv.Shutdown(shut)
	_ = metricsSrv.Shutdown(shut)
}
