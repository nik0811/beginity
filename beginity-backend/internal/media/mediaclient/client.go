// Package mediaclient is the reference resumable upload client. The web
// (TypeScript) and Flutter clients implement the same algorithm; this one
// drives the server test suites and documents the protocol in code.
//
// Algorithm:
//  1. POST /v1/uploads with a core-issued grant → uploadId + session token
//     (persist both: they are all that's needed to resume after a restart).
//  2. GET /v1/uploads/{id} → which parts storage already holds.
//  3. Plan parts sequentially; part size adapts to measured throughput so each
//     part takes ~TargetPartTime (small on bad links: less work lost per failure).
//  4. Upload up to Concurrency parts in parallel straight to object storage via
//     presigned URLs (SHA-256 bound into each signature). Concurrency adapts
//     AIMD-style: +1 after a clean streak, halved after failures.
//  5. Failed parts retry with exponential backoff and full jitter; expired URLs
//     are re-signed; a lost network just pauses until requests succeed again.
//  6. POST complete (idempotent) → asset id; poll status for processing.
package mediaclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

type Options struct {
	BaseURL        string
	HTTP           *http.Client
	MinPart        int64
	MaxPart        int64
	InitialPart    int64
	TargetPartTime time.Duration
	MaxConcurrency int
	MaxRetries     int           // per part, consecutive
	StallTimeout   time.Duration // abort a request that moves no bytes for this long
	Progress       func(Progress)
	Debug          func(format string, args ...any)
}

type Progress struct {
	Uploaded, Total int64
	BytesPerSecond  float64
	ETA             time.Duration
	Concurrency     int
	Retries         int64
}

type Session struct {
	UploadID     string `json:"uploadId"`
	SessionToken string `json:"sessionToken"`
}

type Stats struct {
	BytesSent      int64 // includes retried bytes
	PartsUploaded  int64
	Retries        int64
	Resigned       int64
	Duration       time.Duration
	MaxConcurrency int
	PartSizes      []int64
}

type Client struct {
	o     Options
	stats Stats
	mu    sync.Mutex
}

func New(o Options) *Client {
	if o.HTTP == nil {
		o.HTTP = &http.Client{Timeout: 0}
	}
	if o.MinPart == 0 {
		o.MinPart = 5 << 20
	}
	if o.MaxPart == 0 {
		o.MaxPart = 64 << 20
	}
	if o.InitialPart == 0 {
		o.InitialPart = 5 << 20 // start at the S3 minimum; grow once throughput is known
	}
	if o.StallTimeout == 0 {
		o.StallTimeout = 30 * time.Second
	}
	if o.TargetPartTime == 0 {
		o.TargetPartTime = 12 * time.Second
	}
	if o.MaxConcurrency == 0 {
		o.MaxConcurrency = 6
	}
	if o.MaxRetries == 0 {
		o.MaxRetries = 30
	}
	return &Client{o: o}
}

func (c *Client) Stats() Stats { c.mu.Lock(); defer c.mu.Unlock(); return c.stats }

type apiError struct {
	Status int
	Kind   string `json:"kind"`
	Msg    string `json:"message"`
	Detail json.RawMessage
}

func (e *apiError) Error() string { return fmt.Sprintf("%d %s: %s", e.Status, e.Kind, e.Msg) }

func (c *Client) call(ctx context.Context, method, path, auth string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.o.BaseURL+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	res, err := c.o.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode >= 300 {
		var env struct {
			Error apiError `json:"error"`
		}
		_ = json.Unmarshal(raw, &env)
		env.Error.Status = res.StatusCode
		return &env.Error
	}
	if out != nil && len(raw) > 0 {
		var env struct {
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return err
		}
		return json.Unmarshal(env.Data, out)
	}
	return nil
}

func retryable(err error) bool {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Status >= 500 || ae.Status == 429 || ae.Status == 408
	}
	return err != nil && !errors.Is(err, context.Canceled)
}

// withRetry retries transient control-plane failures (network loss, 5xx, 429).
func (c *Client) withRetry(ctx context.Context, f func() error) error {
	for attempt := 0; ; attempt++ {
		err := f()
		if err == nil || !retryable(err) || attempt >= c.o.MaxRetries {
			return err
		}
		atomic.AddInt64(&c.stats.Retries, 1)
		if err := sleep(ctx, backoff(attempt)); err != nil {
			return err
		}
	}
}

func backoff(attempt int) time.Duration {
	d := 500 * time.Millisecond << min(attempt, 6) // 0.5s → 32s
	return time.Duration(rand.Int64N(int64(d)) + int64(d)/4)
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) Create(ctx context.Context, grantTok, kind, contentType, name string, size int64) (Session, error) {
	var s Session
	err := c.withRetry(ctx, func() error {
		return c.call(ctx, "POST", "/v1/uploads", "Bearer "+grantTok, map[string]any{"kind": kind, "size": size, "contentType": contentType, "fileName": name}, &s)
	})
	return s, err
}

type partState struct {
	Number   int32 `json:"partNumber"`
	Offset   int64 `json:"offset"`
	Size     int64 `json:"size"`
	Uploaded bool  `json:"uploaded"`
}

type Status struct {
	Status        string      `json:"status"`
	DeclaredSize  int64       `json:"declaredSize"`
	UploadedBytes int64       `json:"uploadedBytes"`
	Parts         []partState `json:"parts"`
	Asset         *struct {
		ID         string `json:"id"`
		Status     string `json:"status"`
		DurationMs *int64 `json:"durationMs"`
		Failure    string `json:"failureCode"`
	} `json:"asset"`
}

func (c *Client) Status(ctx context.Context, s Session) (Status, error) {
	var st Status
	err := c.withRetry(ctx, func() error { return c.call(ctx, "GET", "/v1/uploads/"+s.UploadID, "Upload "+s.SessionToken, nil, &st) })
	return st, err
}

type signed struct {
	Number  int32             `json:"partNumber"`
	Offset  int64             `json:"offset"`
	Size    int64             `json:"size"`
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
}

// Upload sends every missing part of file and completes the upload. It is
// safe to call again with the same Session after any interruption.
func (c *Client) Upload(ctx context.Context, s Session, path string) (assetID string, err error) {
	start := time.Now()
	defer func() { c.mu.Lock(); c.stats.Duration += time.Since(start); c.mu.Unlock() }()
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := c.Status(ctx, s)
	if err != nil {
		return "", err
	}
	if st.Status == "completed" && st.Asset != nil {
		return st.Asset.ID, nil
	}
	if st.Status != "uploading" {
		return "", fmt.Errorf("upload is %s", st.Status)
	}
	total := st.DeclaredSize

	// Known layout (from a previous run) + what storage already has.
	type plan struct {
		n         int32
		off, size int64
		sum       []byte
		done      bool
		pre       *signed // signed at planning time (new parts must be declared in order)
	}
	var parts []*plan
	var next int64
	for _, p := range st.Parts {
		parts = append(parts, &plan{n: p.Number, off: p.Offset, size: p.Size, done: p.Uploaded})
		next = p.Offset + p.Size
	}
	var uploaded, inflight atomic.Int64
	uploaded.Store(st.UploadedBytes)

	var (
		rateMu         sync.Mutex
		rate           float64 // EWMA bytes/sec of completed parts (per connection)
		conc           = 3     // parallel TCP streams beat per-flow loss limits on lossy radio links
		streak         int
		failures       atomic.Int64
		firstErr       error
		errOnce        sync.Once
		planMu         sync.Mutex
		cursor         int
		ctxRun, cancel = context.WithCancel(ctx)
	)
	defer cancel()
	nextPartSize := func() int64 {
		rateMu.Lock()
		defer rateMu.Unlock()
		size := c.o.InitialPart
		if rate > 0 {
			size = int64(rate * c.o.TargetPartTime.Seconds())
		}
		size = max(c.o.MinPart, min(c.o.MaxPart, size))
		return size &^ (256<<10 - 1) // 256 KiB aligned
	}
	// Parts must be declared to the server in order; serialize signing.
	var signMu sync.Mutex
	sign := func(p *plan) (signed, error) {
		if p.sum == nil {
			h := sha256.New()
			if _, err := io.Copy(h, io.NewSectionReader(f, p.off, p.size)); err != nil {
				return signed{}, err
			}
			p.sum = h.Sum(nil)
		}
		signMu.Lock()
		defer signMu.Unlock()
		var out struct {
			Parts []signed `json:"parts"`
		}
		err := c.withRetry(ctxRun, func() error {
			return c.call(ctxRun, "POST", "/v1/uploads/"+s.UploadID+"/parts", "Upload "+s.SessionToken,
				map[string]any{"parts": []map[string]any{{"partNumber": p.n, "size": p.size, "sha256": base64.StdEncoding.EncodeToString(p.sum)}}}, &out)
		})
		if err != nil || len(out.Parts) != 1 {
			return signed{}, fmt.Errorf("sign part %d: %w", p.n, err)
		}
		return out.Parts[0], nil
	}
	// take returns the next part to upload, planning new ones as needed.
	take := func() (*plan, error) {
		planMu.Lock()
		defer planMu.Unlock()
		for cursor < len(parts) {
			p := parts[cursor]
			cursor++
			if !p.done {
				return p, nil
			}
		}
		if next >= total {
			return nil, nil
		}
		size := nextPartSize()
		if remaining := total - next; remaining-size < c.o.MinPart {
			size = remaining // fold a would-be tiny tail into this part
			if size > c.o.MaxPart {
				size = remaining / 2
			}
		}
		p := &plan{n: int32(len(parts) + 1), off: next, size: size}
		sp, err := sign(p) // declare now, under planMu, so part numbers reach the server in order
		if err != nil {
			return nil, err
		}
		p.pre = &sp
		parts = append(parts, p)
		next += size
		cursor = len(parts)
		return p, nil
	}
	put := func(p *plan) error {
		var sp signed
		var haveURL bool
		if p.pre != nil {
			sp, haveURL = *p.pre, true
		}
		for attempt := 0; ; attempt++ {
			if !haveURL {
				var err error
				if sp, err = sign(p); err != nil {
					return err
				}
				haveURL = true
			}
			t0 := time.Now()
			reqCtx, reqCancel := context.WithCancel(ctxRun)
			body := &countingReader{r: io.NewSectionReader(f, p.off, p.size), inflight: &inflight}
			body.touch()
			stop := make(chan struct{})
			go func() { // watchdog: silent dead connections (NAT timeouts, radio loss) never error on their own
				t := time.NewTicker(time.Second)
				defer t.Stop()
				for {
					select {
					case <-stop:
						return
					case <-t.C:
						limit := c.o.StallTimeout
						if body.n.Load() == p.size {
							// Body fully handed to the OS: bytes may still sit in socket
							// buffers on a slow link. Allow draining up to 4 MiB at 512 kbps.
							limit += time.Duration(float64(min(p.size, 4<<20)) / (64 << 10) * float64(time.Second))
						}
						if body.idle() > limit {
							reqCancel()
							return
						}
					}
				}
			}()
			req, _ := http.NewRequestWithContext(reqCtx, sp.Method, sp.URL, body)
			req.ContentLength = p.size
			for k, v := range sp.Headers {
				req.Header.Set(k, v)
			}
			res, err := c.o.HTTP.Do(req)
			if err == nil {
				_, _ = io.Copy(io.Discard, res.Body)
				res.Body.Close()
			}
			close(stop)
			reqCancel()
			inflight.Add(-body.n.Load())
			atomic.AddInt64(&c.stats.BytesSent, body.n.Load()) // bytes actually handed to the network
			if err == nil {
				if res.StatusCode == 200 {
					el := time.Since(t0).Seconds()
					rateMu.Lock()
					inst := float64(p.size) / el
					if rate == 0 {
						rate = inst
					} else {
						rate = 0.6*rate + 0.4*inst
					}
					streak++
					if streak >= 2 && conc < c.o.MaxConcurrency {
						conc++
						streak = 0
					}
					rateMu.Unlock()
					uploaded.Add(p.size)
					atomic.AddInt64(&c.stats.PartsUploaded, 1)
					c.mu.Lock()
					c.stats.PartSizes = append(c.stats.PartSizes, p.size)
					c.stats.MaxConcurrency = max(c.stats.MaxConcurrency, conc)
					c.mu.Unlock()
					return nil
				}
				if res.StatusCode == 403 { // URL expired (long outage): re-sign
					haveURL = false
					atomic.AddInt64(&c.stats.Resigned, 1)
				} else if res.StatusCode == 400 {
					return fmt.Errorf("storage rejected part %d (status 400): local file changed?", p.n)
				}
			}
			if ctxRun.Err() != nil {
				return ctxRun.Err()
			}
			if c.o.Debug != nil {
				code := 0
				if res != nil {
					code = res.StatusCode
				}
				c.o.Debug("part %d attempt %d failed after %s: status=%d err=%v sent=%d/%d", p.n, attempt, time.Since(t0).Round(time.Millisecond), code, err, body.n.Load(), p.size)
			}
			failures.Add(1)
			atomic.AddInt64(&c.stats.Retries, 1)
			rateMu.Lock()
			conc = max(2, conc-1) // gentle decrease: failures on mobile are mostly transient
			streak = 0
			rateMu.Unlock()
			if attempt >= c.o.MaxRetries {
				return fmt.Errorf("part %d failed after %d attempts: %v", p.n, attempt+1, err)
			}
			if err := sleep(ctxRun, backoff(attempt)); err != nil {
				return err
			}
		}
	}

	// Scheduler: keep `conc` parts in flight.
	var wg sync.WaitGroup
	sem := make(chan struct{}, c.o.MaxConcurrency)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	report := func() {
		if c.o.Progress == nil {
			return
		}
		el := time.Since(start).Seconds()
		u := min(total, uploaded.Load()+inflight.Load())
		bps := float64(u-st.UploadedBytes) / max(el, 0.001)
		eta := time.Duration(0)
		if bps > 0 {
			eta = time.Duration(float64(total-u) / bps * float64(time.Second))
		}
		rateMu.Lock()
		cc := conc
		rateMu.Unlock()
		c.o.Progress(Progress{Uploaded: u, Total: total, BytesPerSecond: bps, ETA: eta, Concurrency: cc, Retries: atomic.LoadInt64(&c.stats.Retries)})
	}
	inFlight := atomic.Int64{}
loop:
	for {
		rateMu.Lock()
		limit := int64(conc)
		rateMu.Unlock()
		if inFlight.Load() >= limit {
			select {
			case <-ticker.C:
				report()
			case <-ctxRun.Done():
				break loop
			}
			continue
		}
		p, err := take()
		if err != nil {
			errOnce.Do(func() { firstErr = err; cancel() })
			break
		}
		if p == nil {
			break
		}
		sem <- struct{}{}
		inFlight.Add(1)
		wg.Add(1)
		go func(p *plan) {
			defer func() { <-sem; inFlight.Add(-1); wg.Done() }()
			if err := put(p); err != nil {
				errOnce.Do(func() { firstErr = err; cancel() })
				return
			}
			p.done = true
		}(p)
	}
	wg.Wait()
	report()
	if firstErr != nil {
		return "", firstErr
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	var asset struct {
		ID string `json:"id"`
	}
	err = c.withRetry(ctx, func() error {
		return c.call(ctx, "POST", "/v1/uploads/"+s.UploadID+"/complete", "Upload "+s.SessionToken, nil, &asset)
	})
	return asset.ID, err
}

func (c *Client) Abort(ctx context.Context, s Session) error {
	return c.call(ctx, "DELETE", "/v1/uploads/"+s.UploadID, "Upload "+s.SessionToken, nil, nil)
}

// countingReader reports bytes handed to the transport (smooth progress) and
// when the last byte moved (stall detection).
type countingReader struct {
	r        io.Reader
	n        atomic.Int64
	last     atomic.Int64
	inflight *atomic.Int64
}

func (c *countingReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	if n > 0 {
		c.n.Add(int64(n))
		c.inflight.Add(int64(n))
		c.touch()
	}
	return n, err
}

func (c *countingReader) touch()              { c.last.Store(time.Now().UnixNano()) }
func (c *countingReader) idle() time.Duration { return time.Since(time.Unix(0, c.last.Load())) }
