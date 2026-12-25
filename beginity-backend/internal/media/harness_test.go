package media_test

// Integration harness: real PostgreSQL (least-privilege beginity_media role), real
// Redis, real S3-compatible storage (SeaweedFS), real FFmpeg, and the netsim
// emulator in front of BOTH the media API and object storage on one shared
// emulated link. Enable with BEGINITY_MEDIA_IT=1 (see docs/EVIDENCE.md for setup).

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/beginity/backend/internal/grant"
	"github.com/beginity/backend/internal/media"
	"github.com/beginity/backend/internal/media/mediaclient"
	"github.com/beginity/backend/internal/netsim"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

type harness struct {
	t       *testing.T
	db      *pgxpool.Pool
	svc     *media.Service
	signer  *grant.Signer
	store   *media.S3Store
	link    *netsim.Link
	apiURL  string // through netsim
	s3Pub   string // through netsim
	metrics *media.Metrics
	proc    *media.Processor
	queue   *media.Queue
	cancel  context.CancelFunc
	receipt *grant.Verifier
}

func newHarness(t *testing.T, profile string) *harness {
	t.Helper()
	if os.Getenv("BEGINITY_MEDIA_IT") != "1" {
		t.Skip("set BEGINITY_MEDIA_IT=1 with PostgreSQL, Redis, SeaweedFS and FFmpeg running")
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{t: t, cancel: cancel}
	t.Cleanup(cancel)
	var err error
	h.db, err = pgxpool.New(ctx, env("MEDIA_DATABASE_URL", "postgres://beginity_media:local-only-media-db-password@127.0.0.1:5432/beginity?sslmode=disable"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.db.Close)
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6379", Password: env("REDIS_PASSWORD", "local-only-redis-password"), DB: 4})
	t.Cleanup(func() { rdb.Close() })

	// One emulated phone link carries both API calls and storage traffic.
	h.link = netsim.NewLink(netsim.Profiles[profile], uint64(time.Now().UnixNano()))
	s3px, err := h.link.Listen("127.0.0.1:0", "127.0.0.1:8333")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s3px.Close() })
	h.s3Pub = "http://" + s3px.Addr()

	s3cfg := media.S3Config{Endpoint: "http://127.0.0.1:8333", PublicEndpoint: h.s3Pub, Region: "us-east-1",
		AccessKey: env("MEDIA_S3_ACCESS_KEY_ID", "beginity-media-local"), SecretKey: env("MEDIA_S3_SECRET_ACCESS_KEY", "local-only-media-secret"),
		Bucket: "beginity-media", PathStyle: true}
	h.store, err = media.NewS3Store(s3cfg)
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	h.signer, _ = grant.NewSigner("test-k1", priv)
	verifier, _ := grant.NewVerifier(map[string]ed25519.PublicKey{"test-k1": pub})
	h.metrics = media.NewMetrics()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if os.Getenv("BEGINITY_MEDIA_IT_LOG") == "1" {
		log = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}

	// API listener first, so PublicBaseURL can point at its netsim proxy.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	apipx, err := h.link.Listen("127.0.0.1:0", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { apipx.Close() })
	h.apiURL = "http://" + apipx.Addr()
	key := func() []byte { b := make([]byte, 32); rand.Read(b); return b }
	h.svc, err = media.NewService(h.db, h.store, verifier, media.NewRedisLimiter(rdb), media.Config{
		SessionKey: key(), PlaybackKey: key(), PublicBaseURL: h.apiURL, MaxActiveUploads: 50,
		CreatePerHour: 10000, SignPerMinute: 100000, DailyUploads: 100000, DailyBytesPerUser: 1 << 40,
	}, h.metrics, log)
	if err != nil {
		t.Fatal(err)
	}
	rpub, rpriv, _ := ed25519.GenerateKey(rand.Reader)
	rs, _ := grant.NewSignerFor("receipt-k1", rpriv, grant.ReceiptIssuer, grant.ReceiptAudience)
	h.svc.WithReceipts(rs)
	h.receipt, _ = grant.NewVerifierFor(map[string]ed25519.PublicKey{"receipt-k1": rpub}, grant.ReceiptIssuer, grant.ReceiptAudience)
	api := &media.API{Svc: h.svc, Log: log, Metrics: h.metrics, Origins: []string{"http://localhost:3000"}}
	srv := &http.Server{Handler: api.Handler()}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	h.queue = media.NewQueue(h.db, 30*time.Second)
	h.proc = &media.Processor{DB: h.db, Store: h.store, Scanner: media.AllowScanner{}, Log: log, Metrics: h.metrics,
		TmpDir: t.TempDir(), FFmpeg: "ffmpeg", FFprobe: "ffprobe", Preset: "veryfast", MaxProbe: 30 * time.Second}
	return h
}

func (h *harness) startWorker() {
	ctx, cancel := context.WithCancel(context.Background())
	h.t.Cleanup(cancel)
	w := &media.Worker{ID: "it-" + uuid.NewString()[:8], Queue: h.queue, Processor: h.proc, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Metrics: h.metrics, Poll: 200 * time.Millisecond}
	go w.Run(ctx, nil)
}

func (h *harness) uploadGrant(user, kind string, maxBytes int64) string {
	tok, _, err := h.signer.Issue(grant.Claims{Subject: user, Scope: grant.ScopeUpload, Kind: kind, MaxBytes: maxBytes}, 10*time.Minute)
	if err != nil {
		h.t.Fatal(err)
	}
	return tok
}

func (h *harness) playGrant(user, asset string) string {
	tok, _, err := h.signer.Issue(grant.Claims{Subject: user, Scope: grant.ScopePlay, AssetID: asset}, 10*time.Minute)
	if err != nil {
		h.t.Fatal(err)
	}
	return tok
}

func (h *harness) client(o mediaclient.Options) *mediaclient.Client {
	o.BaseURL = h.apiURL
	if o.HTTP == nil {
		o.HTTP = &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 16, ResponseHeaderTimeout: 60 * time.Second}}
	}
	return mediaclient.New(o)
}

func (h *harness) waitAsset(id string, timeout time.Duration) (status, failure string) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var fc *string
		if err := h.db.QueryRow(context.Background(), `SELECT status, failure_code FROM media.assets WHERE id = $1`, id).Scan(&status, &fc); err != nil {
			h.t.Fatal(err)
		}
		if fc != nil {
			failure = *fc
		}
		if status != "processing" {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	h.t.Fatalf("asset %s still processing after %s", id, timeout)
	return
}

// --------- fixtures ---------

func ffmpegFixture(t *testing.T, name string, args ...string) string {
	t.Helper()
	dir := filepath.Join(os.TempDir(), "beginity-media-fixtures")
	os.MkdirAll(dir, 0o755)
	out := filepath.Join(dir, name)
	if _, err := os.Stat(out); err == nil {
		return out
	}
	cmd := exec.Command("ffmpeg", append(append([]string{"-v", "error", "-y"}, args...), out)...)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture %s: %v %s", name, err, b)
	}
	return out
}

// videoFixture: x264 at a fixed high bitrate so file size is predictable.
func videoFixture(t *testing.T, name string, w, h, seconds, kbps int) string {
	return ffmpegFixture(t, name, "-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%dx%d:rate=30", w, h),
		"-f", "lavfi", "-i", "sine=frequency=330:sample_rate=48000", "-t", fmt.Sprint(seconds),
		"-c:v", "libx264", "-preset", "ultrafast", "-b:v", fmt.Sprintf("%dk", kbps), "-maxrate", fmt.Sprintf("%dk", kbps), "-bufsize", fmt.Sprintf("%dk", kbps),
		"-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", "-movflags", "+faststart")
}

func randomFile(t *testing.T, size int64) string {
	f, err := os.CreateTemp(t.TempDir(), "rand-*")
	if err != nil {
		t.Fatal(err)
	}
	io.CopyN(f, rand.Reader, size)
	f.Close()
	return f.Name()
}

func getJSON(t *testing.T, url, auth string, out any) int {
	req, _ := http.NewRequest("GET", url, nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if out != nil {
		var env struct {
			Data json.RawMessage `json:"data"`
		}
		json.NewDecoder(res.Body).Decode(&env)
		json.Unmarshal(env.Data, out)
	}
	return res.StatusCode
}

type evidence struct {
	Test   string         `json:"test"`
	Result map[string]any `json:"result"`
}

// record appends a machine-readable evidence line (docs/EVIDENCE.md is built from these).
func record(t *testing.T, result map[string]any) {
	path := env("BEGINITY_EVIDENCE_FILE", "")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	json.NewEncoder(f).Encode(evidence{Test: t.Name(), Result: result})
}

func (h *harness) manageGrant(user, asset string) string {
	tok, _, err := h.signer.Issue(grant.Claims{Subject: user, Scope: grant.ScopeManage, AssetID: asset}, 10*time.Minute)
	if err != nil {
		h.t.Fatal(err)
	}
	return tok
}
