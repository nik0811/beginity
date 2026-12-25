package media

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/beginity/backend/internal/config"
	"github.com/beginity/backend/internal/grant"
)

// Env is the media service process configuration. It fails closed: missing
// secrets or insecure production settings stop the process at startup.
type Env struct {
	Environment string
	HTTPAddr    string
	MetricsAddr string
	// WorkerMetricsAddr is separate so media-api and media-worker can run on
	// one host (local development) without fighting over a port.
	WorkerMetricsAddr string
	DatabaseURL       string
	RedisURL          string
	S3                S3Config
	GrantKeys         map[string]ed25519.PublicKey
	ReceiptKeyID      string
	ReceiptKey        ed25519.PrivateKey
	Service           Config
	Origins           []string
	WorkerConcurrency int
	TmpDir            string
	FFmpeg, FFprobe   string
	Preset            string
}

func LoadEnv() (Env, error) {
	e := Env{Environment: os.Getenv("APP_ENV")}
	if e.Environment != "development" && e.Environment != "test" && e.Environment != "production" {
		return e, errors.New("APP_ENV must be development, test, or production")
	}
	prod := e.Environment == "production"
	get := func(k, def string) string {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
		return def
	}
	e.HTTPAddr = get("MEDIA_HTTP_ADDR", "127.0.0.1:8090")
	e.MetricsAddr = get("MEDIA_METRICS_ADDR", "127.0.0.1:9090")
	e.WorkerMetricsAddr = get("MEDIA_WORKER_METRICS_ADDR", "127.0.0.1:9091")
	e.DatabaseURL = get("MEDIA_DATABASE_URL", "")
	if err := config.ValidateDatabaseURL(e.DatabaseURL, e.Environment); err != nil {
		return e, fmt.Errorf("MEDIA_DATABASE_URL: %w", err)
	}
	e.RedisURL = get("MEDIA_REDIS_URL", get("REDIS_URL", ""))
	if u, err := url.Parse(e.RedisURL); err != nil || (u.Scheme != "redis" && u.Scheme != "rediss") || (prod && u.Scheme != "rediss") {
		return e, errors.New("MEDIA_REDIS_URL must be redis:// (rediss:// in production)")
	}
	e.S3 = S3Config{
		Endpoint: get("MEDIA_S3_ENDPOINT", ""), PublicEndpoint: get("MEDIA_S3_PUBLIC_ENDPOINT", ""),
		Region: get("MEDIA_S3_REGION", "us-east-1"), Bucket: get("MEDIA_S3_BUCKET", ""),
		AccessKey: get("MEDIA_S3_ACCESS_KEY_ID", ""), SecretKey: get("MEDIA_S3_SECRET_ACCESS_KEY", ""),
		PathStyle: get("MEDIA_S3_PATH_STYLE", "false") == "true",
	}
	if e.S3.Bucket == "" || e.S3.AccessKey == "" || e.S3.SecretKey == "" {
		return e, errors.New("MEDIA_S3_BUCKET and S3 credentials are required")
	}
	if prod {
		for _, ep := range []string{e.S3.Endpoint, e.S3.PublicEndpoint} {
			if ep != "" && !strings.HasPrefix(ep, "https://") {
				return e, errors.New("S3 endpoints must use HTTPS in production")
			}
		}
	}
	keys, err := grant.ParsePublicKeys(get("MEDIA_GRANT_PUBLIC_KEYS", ""))
	if err != nil {
		return e, fmt.Errorf("MEDIA_GRANT_PUBLIC_KEYS: %w", err)
	}
	e.GrantKeys = keys
	e.ReceiptKeyID = get("MEDIA_RECEIPT_KEY_ID", "")
	if rk, err := grant.ParsePrivateKey(get("MEDIA_RECEIPT_SIGNING_KEY", "")); err == nil && e.ReceiptKeyID != "" {
		e.ReceiptKey = rk
	} else {
		return e, errors.New("MEDIA_RECEIPT_KEY_ID and MEDIA_RECEIPT_SIGNING_KEY (base64 Ed25519) are required")
	}
	sk, err := decodeKey(get("MEDIA_SESSION_KEY", ""))
	if err != nil {
		return e, fmt.Errorf("MEDIA_SESSION_KEY: %w", err)
	}
	pk, err := decodeKey(get("MEDIA_PLAYBACK_KEY", ""))
	if err != nil {
		return e, fmt.Errorf("MEDIA_PLAYBACK_KEY: %w", err)
	}
	e.Service = Config{
		SessionKey: sk, PlaybackKey: pk,
		DeliveryMode:  get("MEDIA_DELIVERY_MODE", "presigned"),
		PublicBaseURL: strings.TrimRight(get("MEDIA_PUBLIC_BASE_URL", ""), "/"),
		CDNBaseURL:    strings.TrimRight(get("MEDIA_CDN_BASE_URL", ""), "/"),
	}
	if v, err := strconv.ParseInt(get("MEDIA_DAILY_BYTES_PER_USER", "0"), 10, 64); err == nil {
		e.Service.DailyBytesPerUser = v
	}
	if v, err := strconv.Atoi(get("MEDIA_MAX_ACTIVE_UPLOADS", "0")); err == nil {
		e.Service.MaxActiveUploads = v
	}
	if prod && (!strings.HasPrefix(e.Service.PublicBaseURL, "https://") || (e.Service.CDNBaseURL != "" && !strings.HasPrefix(e.Service.CDNBaseURL, "https://"))) {
		return e, errors.New("public media URLs must use HTTPS in production")
	}
	for _, o := range strings.Split(get("MEDIA_WEB_ORIGINS", "http://localhost:3000"), ",") {
		if o = strings.TrimSpace(o); o != "" {
			if prod && !strings.HasPrefix(o, "https://") {
				return e, errors.New("MEDIA_WEB_ORIGINS must use HTTPS in production")
			}
			e.Origins = append(e.Origins, o)
		}
	}
	e.WorkerConcurrency, _ = strconv.Atoi(get("MEDIA_WORKER_CONCURRENCY", "1"))
	if e.WorkerConcurrency < 1 {
		e.WorkerConcurrency = 1
	}
	e.TmpDir = get("MEDIA_TMP_DIR", os.TempDir())
	e.FFmpeg, e.FFprobe = get("MEDIA_FFMPEG", "/usr/bin/ffmpeg"), get("MEDIA_FFPROBE", "/usr/bin/ffprobe")
	e.Preset = get("MEDIA_X264_PRESET", "veryfast")
	return e, nil
}

func decodeKey(b64 string) ([]byte, error) {
	k, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(k) < 32 {
		return nil, errors.New("must be base64 of at least 32 random bytes")
	}
	return k, nil
}
