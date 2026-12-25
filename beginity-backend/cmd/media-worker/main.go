// Command media-worker runs FFmpeg processing jobs from the durable PostgreSQL
// queue and the upload janitor. Scale replicas independently of the APIs.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/beginity/backend/internal/ai"
	"github.com/beginity/backend/internal/media"
	"github.com/jackc/pgx/v5/pgxpool"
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
	db, err := pgxpool.New(startCtx, env.DatabaseURL)
	if err != nil || db.Ping(startCtx) != nil {
		log.Error("database unavailable")
		os.Exit(1)
	}
	defer db.Close()
	store, err := media.NewS3Store(env.S3)
	if err != nil {
		log.Error("object storage configuration invalid", "error", err)
		os.Exit(1)
	}
	metrics := media.NewMetrics()
	queue := media.NewQueue(db, 2*time.Minute)
	metrics.Gauge("media_queue_depth", func() float64 { q, _, _ := queue.Depth(context.Background()); return float64(q) })
	metrics.Gauge("media_queue_running", func() float64 { _, r, _ := queue.Depth(context.Background()); return float64(r) })
	metrics.Gauge("media_queue_dead", func() float64 { _, _, d := queue.Depth(context.Background()); return float64(d) })
	proc := &media.Processor{DB: db, Store: store, Scanner: media.AllowScanner{}, Log: log, Metrics: metrics,
		TmpDir: env.TmpDir, FFmpeg: env.FFmpeg, FFprobe: env.FFprobe, Preset: env.Preset, MaxProbe: 60 * time.Second}
	if addr := os.Getenv("MEDIA_CLAMD_ADDR"); addr != "" {
		proc.Scanner = &media.ClamdScanner{Addr: addr, Timeout: 2 * time.Minute}
	}
	// Pictures and video frames are judged by a vision model you host (AI_VISION_MODEL).
	// Left unset, uploads are processed as before and only their text is checked.
	vision, err := ai.RoleFromEnv(ai.RoleVision)
	if err != nil {
		log.Error("invalid vision model configuration", "error", err)
		os.Exit(1)
	}
	if vision != nil {
		proc.Visual = media.VisionChecker{Chat: vision.ChatImages, Model: vision.Model}
		if raw := strings.TrimSpace(os.Getenv("MEDIA_VISION_FRAMES")); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 || n > 60 {
				log.Error("MEDIA_VISION_FRAMES must be between 1 and 60")
				os.Exit(1)
			}
			proc.VisualFrames = n
		}
	}
	// What is said in podcasts and in the soundtrack of shorts and videos is written down
	// by a model that accepts audio (AI_AUDIO_MODEL) and judged by the text model (AI_MODEL).
	audio, err := ai.RoleFromEnv(ai.RoleAudio)
	if err != nil {
		log.Error("invalid audio model configuration", "error", err)
		os.Exit(1)
	}
	if audio != nil {
		text, err := ai.FromEnv()
		if err != nil || text == nil {
			log.Error("AI_AUDIO_MODEL is set, so AI_BASE_URL and AI_MODEL must name the text model that judges the transcript", "error", err)
			os.Exit(1)
		}
		// AI_TIMEOUT_MS is tuned for a member waiting on a post. Nobody waits on this.
		text.Timeout = time.Minute
		proc.Audio = media.SpeechChecker{Transcribe: audio.Transcribe, Judge: text.Chat, Model: audio.Model + " + " + text.Model}
	}
	if vision != nil || audio != nil {
		proc.VisualAllowsOnFailure = strings.EqualFold(strings.TrimSpace(os.Getenv("AI_MODERATION_ON_ERROR")), "allow")
		// An upload waits this long for a model that is not answering before it is finished
		// without a verdict (and checked later). Must stay under the 30 minutes the apps wait.
		proc.VisualWait = 15 * time.Minute
		if raw := strings.TrimSpace(os.Getenv("MEDIA_VISION_WAIT_MINUTES")); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 0 || n > 25 {
				log.Error("MEDIA_VISION_WAIT_MINUTES must be between 0 and 25")
				os.Exit(1)
			}
			proc.VisualWait = time.Duration(n) * time.Minute
		}
		if vision != nil {
			log.Info("visual check enabled", "model", vision.Model, "on_error_allow", proc.VisualAllowsOnFailure, "wait_minutes", proc.VisualWait.Minutes())
		}
		if audio != nil {
			log.Info("audio check enabled", "model", audio.Model, "on_error_allow", proc.VisualAllowsOnFailure, "wait_minutes", proc.VisualWait.Minutes())
		}
		go func() { // once a minute: uploads a model missed get their check once it is back
			t := time.NewTicker(time.Minute)
			defer t.Stop()
			for {
				if n, err := proc.RecheckUnchecked(ctx); err != nil {
					log.Warn("recheck of unchecked uploads failed", "error", err)
				} else if n > 0 {
					log.Info("uploads checked now that the models answer", "count", n)
				}
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		}()
	}
	// LISTEN/NOTIFY wakes idle workers as soon as an upload completes.
	wake := make(chan struct{}, env.WorkerConcurrency)
	go listen(ctx, db, wake, log)

	host, _ := os.Hostname()
	var wg sync.WaitGroup
	for i := 0; i < env.WorkerConcurrency; i++ {
		w := &media.Worker{ID: host + "-" + strconv.Itoa(os.Getpid()) + "-" + strconv.Itoa(i), Queue: queue, Processor: proc, Log: log, Metrics: metrics, Poll: 5 * time.Second}
		wg.Add(1)
		go func() { defer wg.Done(); w.Run(ctx, wake) }()
	}
	j := &media.Janitor{DB: db, Store: store, Log: log, Metrics: metrics, OrphanAge: 48 * time.Hour}
	go j.Run(ctx, 10*time.Minute)

	mux := http.NewServeMux()
	mux.Handle("/metrics", metrics.Handler())
	mux.HandleFunc("/health/live", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	msrv := &http.Server{Addr: env.WorkerMetricsAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := msrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("metrics server stopped", "error", err)
		}
	}()
	log.Info("media-worker started", "concurrency", env.WorkerConcurrency, "metrics", env.WorkerMetricsAddr)
	<-ctx.Done()
	log.Info("draining workers")
	wg.Wait()
	_ = msrv.Shutdown(context.Background())
}

func listen(ctx context.Context, db *pgxpool.Pool, wake chan<- struct{}, log *slog.Logger) {
	for ctx.Err() == nil {
		conn, err := db.Acquire(ctx)
		if err != nil {
			time.Sleep(2 * time.Second)
			continue
		}
		if _, err := conn.Exec(ctx, "LISTEN media_jobs"); err != nil {
			conn.Release()
			time.Sleep(2 * time.Second)
			continue
		}
		for {
			if _, err := conn.Conn().WaitForNotification(ctx); err != nil {
				break
			}
			select {
			case wake <- struct{}{}:
			default:
			}
		}
		conn.Release()
		if ctx.Err() == nil {
			log.Warn("job notification listener reconnecting")
		}
	}
}
