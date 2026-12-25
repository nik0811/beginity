package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/beginity/backend/graph"
	"github.com/beginity/backend/internal/ai"
	"github.com/beginity/backend/internal/app"
	"github.com/beginity/backend/internal/config"
	"github.com/beginity/backend/internal/grant"
	"github.com/beginity/backend/internal/identity"
	"github.com/beginity/backend/internal/media"
	"github.com/beginity/backend/internal/push"
	"github.com/beginity/backend/internal/transport/graphqlserver"
	"github.com/beginity/backend/internal/transport/httpmiddleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg, err := config.Load()
	if err != nil {
		logger.Error("invalid configuration", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	startupCtx, cancelStartup := context.WithTimeout(ctx, 8*time.Second)
	defer cancelStartup()

	poolCfg, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		logger.Error("database configuration is invalid")
		os.Exit(1)
	}
	// pgx allows max(4, CPUs) connections unless told otherwise, and four is few enough that
	// requests queue behind each other under ordinary load. DATABASE_URL can set its own
	// size with pool_max_conns; without it, use one that suits a single replica.
	if !strings.Contains(cfg.DatabaseURL, "pool_max_conns=") {
		poolCfg.MaxConns = 20
	}
	pool, err := pgxpool.NewWithConfig(startupCtx, poolCfg)
	if err != nil {
		logger.Error("database initialization failed")
		os.Exit(1)
	}
	defer pool.Close()
	if err := pool.Ping(startupCtx); err != nil {
		logger.Error("database is unavailable")
		os.Exit(1)
	}

	redisOptions, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		logger.Error("redis configuration is invalid")
		os.Exit(1)
	}
	cache := redis.NewClient(redisOptions)
	defer cache.Close()
	if err := cache.Ping(startupCtx).Err(); err != nil {
		logger.Error("redis is unavailable")
		os.Exit(1)
	}

	authCfg, err := config.LoadAuth(cfg.Environment)
	if err != nil {
		logger.Error("invalid auth configuration", "error", err)
		os.Exit(1)
	}
	var mailer identity.Mailer = identity.DevFileMailer{Dir: authCfg.DevMailDir}
	switch authCfg.Mailer {
	case "smtp":
		mailer = identity.SMTPMailer{Addr: authCfg.SMTPAddr, Username: authCfg.SMTPUser, Password: authCfg.SMTPPassword, From: authCfg.SMTPFrom, Timeout: authCfg.SMTPTimeout}
	case "mailgun":
		mailer = identity.MailgunMailer{Domain: authCfg.MailgunDomain, APIKey: authCfg.MailgunAPIKey, APIBase: authCfg.MailgunAPIBase, From: authCfg.MailgunFrom, Timeout: authCfg.SMTPTimeout}
	}
	grantKey, err := grant.ParsePrivateKey(authCfg.GrantSigningKey)
	if err != nil {
		logger.Error("invalid media grant signing key")
		os.Exit(1)
	}
	signer, err := grant.NewSigner(authCfg.GrantKeyID, grantKey)
	if err != nil {
		logger.Error("invalid media grant signer", "error", err)
		os.Exit(1)
	}
	receiptKeys, err := grant.ParsePublicKeys(authCfg.ReceiptPublicKeys)
	if err != nil {
		logger.Error("invalid media receipt keys", "error", err)
		os.Exit(1)
	}
	receipts, err := grant.NewVerifierFor(receiptKeys, grant.ReceiptIssuer, grant.ReceiptAudience)
	if err != nil {
		logger.Error("invalid media receipt verifier", "error", err)
		os.Exit(1)
	}
	limiter := media.NewRedisLimiter(cache)
	// Numbers to watch and alert on, in Prometheus text format (see METRICS_ADDR below).
	metrics := media.NewMetrics()
	metrics.Gauge("api_db_pool_acquired", func() float64 { return float64(pool.Stat().AcquiredConns()) })
	metrics.Gauge("api_db_pool_idle", func() float64 { return float64(pool.Stat().IdleConns()) })
	metrics.Gauge("api_db_pool_max", func() float64 { return float64(pool.Stat().MaxConns()) })
	metrics.Gauge("api_goroutines", func() float64 { return float64(runtime.NumGoroutine()) })
	idSvc := &identity.Service{DB: pool, Mailer: mailer, Limiter: limiter, Pepper: authCfg.Pepper, Log: logger}
	domain := &app.App{DB: pool, Grants: signer, Receipts: receipts, MediaBaseURL: authCfg.MediaBaseURL, PIIKey: authCfg.PIIKey, Limiter: limiter, Log: logger,
		// Trending topics are the same for everyone and shown on every page: count them once
		// every few minutes, not once per page view.
		TopicsTTL: 5 * time.Minute}
	// The automatic content check runs on a language model you host yourself (AI_BASE_URL,
	// AI_MODEL). Left unset, everything publishes as before and only reports moderate.
	model, err := ai.FromEnv()
	if err != nil {
		logger.Error("invalid AI configuration", "error", err)
		os.Exit(1)
	}
	if model != nil {
		// The breaker keeps posting fast while the model is down: held, not waiting on a timeout.
		domain.Screener = app.WithBreaker(app.LLMScreener{Chat: model.Chat, Model: model.Model})
		domain.ScreenAllowsOnFailure = strings.EqualFold(strings.TrimSpace(os.Getenv("AI_MODERATION_ON_ERROR")), "allow")
		logger.Info("automatic content check enabled", "model", model.Model, "on_error_allow", domain.ScreenAllowsOnFailure)
	}
	// A reasoning model, when you host one (AI_REASONING_MODEL), takes a second look at text
	// the first check was unsure about, so less of it waits for a person.
	reasoning, err := ai.RoleFromEnv(ai.RoleReasoning)
	if err != nil {
		logger.Error("invalid reasoning model configuration", "error", err)
		os.Exit(1)
	}
	if reasoning != nil {
		domain.SecondScreener = app.LLMScreener{Chat: reasoning.Chat, Model: reasoning.Model, Policy: app.SecondLookPolicy}
		logger.Info("second look by the reasoning model enabled", "model", reasoning.Model)
	}
	if authCfg.TwilioAccountSID != "" {
		domain.SMS = identity.TwilioTexter{AccountSID: authCfg.TwilioAccountSID, AuthToken: authCfg.TwilioAuthToken, From: authCfg.TwilioFrom}
		logger.Info("phone verification sms enabled")
	}
	if creds := strings.TrimSpace(os.Getenv("FIREBASE_CREDENTIALS")); creds != "" {
		domain.Push = &push.FCM{Credentials: creds}
		logger.Info("push notifications enabled")
	}
	// ADMIN_EMAILS names the accounts that run the platform (comma separated). They sign in
	// like anyone else, with an emailed code; this only gives those accounts the admin role.
	if list := strings.TrimSpace(os.Getenv("ADMIN_EMAILS")); list != "" {
		domain.AdminEmails = strings.Split(list, ",")
	}
	// Once a minute: apply ADMIN_EMAILS (so a new admin needs no database access), and look
	// again at anything held only because the model could not be reached.
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			if n, err := domain.PromoteAdmins(ctx, domain.AdminEmails); err != nil {
				logger.Warn("could not apply ADMIN_EMAILS", "error", err)
			} else if n > 0 {
				logger.Info("admin role granted from ADMIN_EMAILS", "accounts", n)
			}
			if n, err := domain.RecheckUnchecked(ctx); err != nil {
				logger.Warn("could not recheck held content", "error", err)
			} else if n > 0 {
				logger.Info("held content rechecked now that the model answers", "cases", n)
			}
			if n, err := domain.SecondLook(ctx); err != nil {
				logger.Warn("second look failed", "error", err)
			} else if n > 0 {
				logger.Info("held text settled by the reasoning model", "cases", n)
			}
			if n, err := domain.PurgeRefusedMedia(ctx); err != nil {
				logger.Warn("could not delete refused uploads", "error", err)
			} else if n > 0 {
				logger.Info("refused uploads past their retention queued for deletion", "uploads", n)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	go func() {
		t := time.NewTicker(20 * time.Second)
		defer t.Stop()
		for {
			if n, err := domain.DeliverPushes(ctx); err != nil {
				logger.Warn("push delivery failed", "error", err)
			} else if n > 0 {
				logger.Info("push notifications sent", "count", n)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	go func() { // hourly: delete expired sign-in codes and sessions that can no longer be used
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			if n, err := idSvc.Reap(ctx); err != nil {
				logger.Warn("auth cleanup failed", "error", err)
			} else if n > 0 {
				logger.Info("expired sign-in codes and sessions removed", "rows", n)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	go func() { // deliver media deletions to the media service (retried with backoff)
		client := &http.Client{Timeout: 15 * time.Second}
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			if n, err := domain.ProcessMediaOutbox(ctx, client, authCfg.MediaInternalURL); err != nil {
				logger.Warn("media outbox run failed", "error", err)
			} else if n > 0 {
				logger.Info("media assets deleted", "count", n)
			}
			// Uploads held only because the vision model was away: act on its answer once it has one.
			if n, err := domain.RecheckUncheckedMedia(ctx, client, authCfg.MediaInternalURL); err != nil {
				logger.Warn("could not recheck held uploads", "error", err)
			} else if n > 0 {
				logger.Info("held uploads settled now that the vision model answers", "cases", n)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	resolver := &graph.Resolver{
		App:          domain,
		Identity:     idSvc,
		MediaGrants:  signer,
		MediaBaseURL: authCfg.MediaBaseURL,
	}

	mux := http.NewServeMux()
	mux.Handle("/graphql", graphqlserver.New(cfg.Environment, resolver, cfg.TrustedProxies,
		graphqlserver.WithLimiter(limiter), graphqlserver.WithLogger(logger), graphqlserver.WithMetrics(metrics)))
	mux.HandleFunc("/health/live", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/health/ready", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		checkCtx, cancel := context.WithTimeout(r.Context(), 1500*time.Millisecond)
		defer cancel()
		if err := pool.Ping(checkCtx); err != nil {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		if err := cache.Ping(checkCtx).Err(); err != nil {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ready"))
	})

	httpHandler := httpmiddleware.Chain(
		mux,
		httpmiddleware.RequestID,
		httpmiddleware.Metrics(metrics),
		httpmiddleware.SecurityHeaders,
		httpmiddleware.CORS(cfg.WebOrigins),
		httpmiddleware.Methods(http.MethodGet, http.MethodPost, http.MethodOptions),
		httpmiddleware.BodyLimit(1<<20),
		httpmiddleware.RequestTimeout(12*time.Second),
		httpmiddleware.Recover(logger),
		httpmiddleware.AccessLog(logger),
	)

	server := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           httpHandler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	// Metrics get their own listener so they are never reachable through the public port.
	// METRICS_ADDR defaults to loopback; set it to 0.0.0.0:9092 for a scraper on a private
	// network, or to "off".
	metricsAddr := strings.TrimSpace(os.Getenv("METRICS_ADDR"))
	if metricsAddr == "" {
		metricsAddr = "127.0.0.1:9092"
	}
	var metricsServer *http.Server
	if !strings.EqualFold(metricsAddr, "off") {
		metricsMux := http.NewServeMux()
		metricsMux.Handle("/metrics", metrics.Handler())
		metricsServer = &http.Server{Addr: metricsAddr, Handler: metricsMux, ReadHeaderTimeout: 5 * time.Second}
		go func() {
			// A metrics port that cannot open must not take the API down with it.
			if err := metricsServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("metrics server stopped", "addr", metricsAddr, "error", err)
			}
		}()
	}
	serverErrors := make(chan error, 1)
	go func() {
		logger.Info("backend listening", "addr", cfg.HTTPAddr, "environment", cfg.Environment)
		serverErrors <- server.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
	case err := <-serverErrors:
		if !errors.Is(err, http.ErrServerClosed) {
			logger.Error("http server stopped", "error", err)
		}
	}

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancelShutdown()
	if err := server.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful shutdown failed", "error", fmt.Errorf("http: %w", err))
	}
	if metricsServer != nil {
		_ = metricsServer.Shutdown(shutdownCtx)
	}
}
