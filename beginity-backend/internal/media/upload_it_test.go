package media_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/beginity/backend/internal/media/mediaclient"
	"github.com/beginity/backend/internal/netsim"
	"github.com/google/uuid"
)

// End to end on an unshaped link: upload → complete → FFmpeg → ready → HLS.
func TestUploadProcessPlay(t *testing.T) {
	h := newHarness(t, "unshaped")
	h.startWorker()
	src := videoFixture(t, "landscape720.mp4", 1280, 720, 20, 6000)
	st, _ := os.Stat(src)
	user := uuid.NewString()
	c := h.client(mediaclient.Options{})
	ctx := context.Background()
	s, err := c.Create(ctx, h.uploadGrant(user, "video", 1<<30), "video", "video/mp4", "demo.mp4", st.Size())
	if err != nil {
		t.Fatal(err)
	}
	asset, err := c.Upload(ctx, s, src)
	if err != nil {
		t.Fatal(err)
	}
	status, fc := h.waitAsset(asset, 3*time.Minute)
	if status != "ready" {
		t.Fatalf("asset %s %s", status, fc)
	}
	var pb struct {
		HLS        string `json:"hlsUrl"`
		Poster     string `json:"posterUrl"`
		DurationMs int64  `json:"durationMs"`
		Renditions []struct {
			Name      string `json:"name"`
			Height    int    `json:"height"`
			Bandwidth int    `json:"bandwidth"`
		} `json:"renditions"`
	}
	if code := getJSON(t, h.apiURL+"/v1/assets/"+asset+"/playback", "Bearer "+h.playGrant(user, asset), &pb); code != 200 {
		t.Fatalf("playback %d", code)
	}
	if pb.HLS == "" || pb.Poster == "" || len(pb.Renditions) != 4 || pb.DurationMs < 19000 {
		t.Fatalf("playback payload %+v", pb)
	}
	// Status endpoint reports the processed asset to the uploader.
	stat, err := c.Status(ctx, s)
	if err != nil || stat.Asset == nil || stat.Asset.Status != "ready" {
		t.Fatalf("status %+v %v", stat, err)
	}
	rs := []string{}
	for _, r := range pb.Renditions {
		rs = append(rs, fmt.Sprintf("%s@%dkbps", r.Name, r.Bandwidth/1000))
	}
	record(t, map[string]any{"sourceBytes": st.Size(), "renditions": rs, "durationMs": pb.DurationMs, "uploadSeconds": c.Stats().Duration.Seconds()})
}

// App killed mid-upload, restarted with only {uploadId, sessionToken} persisted:
// the new client must resume from storage's part list, not restart.
func TestResumeAfterAppRestart(t *testing.T) {
	h := newHarness(t, "4g-typ")
	h.startWorker()
	const size = 40 << 20
	src := randomFile(t, size)
	user := uuid.NewString()
	ctx := context.Background()

	first := h.client(mediaclient.Options{InitialPart: 5 << 20, MaxPart: 8 << 20})
	s, err := first.Create(ctx, h.uploadGrant(user, "video", size), "video", "video/mp4", "big.mp4", size)
	if err != nil {
		t.Fatal(err)
	}
	killCtx, kill := context.WithCancel(ctx)
	go func() {
		for {
			time.Sleep(200 * time.Millisecond)
			st, err := first.Status(ctx, s)
			if err == nil && st.UploadedBytes >= size*4/10 {
				kill() // app process dies: in-flight requests are cut
				return
			}
		}
	}()
	_, err = first.Upload(killCtx, s, src)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected interruption, got %v", err)
	}
	mid, _ := first.Status(ctx, s)
	t.Logf("killed at %d/%d bytes (%d parts in storage)", mid.UploadedBytes, size, countUploaded(mid))

	// "Restart": brand-new client, same persisted session.
	second := h.client(mediaclient.Options{InitialPart: 5 << 20, MaxPart: 8 << 20})
	asset, err := second.Upload(ctx, s, src)
	if err != nil {
		t.Fatal(err)
	}
	resent := second.Stats().BytesSent
	if resent > size-mid.UploadedBytes+16<<20 { // allow a couple of parts that were mid-flight
		t.Fatalf("resume re-sent %d bytes; only %d were missing", resent, size-mid.UploadedBytes)
	}
	// Random bytes are not a video: worker must verify integrity, then reject the format.
	status, fc := h.waitAsset(asset, time.Minute)
	if status != "rejected" || fc != "unsupported_format" {
		t.Fatalf("asset %s/%s; expected integrity pass then format rejection", status, fc)
	}
	record(t, map[string]any{"fileBytes": size, "uploadedBeforeKill": mid.UploadedBytes, "bytesSentAfterRestart": resent,
		"missingAtRestart": size - mid.UploadedBytes, "workerVerdict": status + "/" + fc})
}

func countUploaded(st mediaclient.Status) int {
	n := 0
	for _, p := range st.Parts {
		if p.Uploaded {
			n++
		}
	}
	return n
}

// Upload real video bytes across 4G conditions; each must finish with every
// byte verified by the worker (per-part SHA-256) and transcode successfully.
func TestUploadAcross4GProfiles(t *testing.T) {
	cases := []struct {
		profile string
		mb      int
		kbps    int
	}{
		{"4g-good", 30, 12000},
		{"4g-typ", 16, 6400},
		{"4g-poor", 6, 2400},
	}
	for _, tc := range cases {
		t.Run(tc.profile, func(t *testing.T) {
			h := newHarness(t, tc.profile)
			h.startWorker()
			secs := tc.mb * 8 * 1024 / tc.kbps
			src := videoFixture(t, fmt.Sprintf("v-%s.mp4", tc.profile), 1280, 720, secs, tc.kbps)
			st, _ := os.Stat(src)
			user := uuid.NewString()
			var mu sync.Mutex
			var samples []mediaclient.Progress
			c := h.client(mediaclient.Options{Progress: func(p mediaclient.Progress) {
				mu.Lock()
				samples = append(samples, p)
				if os.Getenv("BEGINITY_TRACE") == "1" && len(samples)%10 == 0 {
					t.Logf("progress %d/%d conc=%d retries=%d link=%+v", p.Uploaded, p.Total, p.Concurrency, p.Retries, h.link.Stats())
				}
				mu.Unlock()
			}, Debug: func(f string, a ...any) {
				if os.Getenv("BEGINITY_TRACE") == "1" {
					t.Logf(f, a...)
				}
			}})
			ctx := context.Background()
			start := time.Now()
			s, err := c.Create(ctx, h.uploadGrant(user, "video", 1<<30), "video", "video/mp4", "clip.mp4", st.Size())
			if err != nil {
				t.Fatal(err)
			}
			asset, err := c.Upload(ctx, s, src)
			if err != nil {
				t.Fatal(err)
			}
			el := time.Since(start)
			status, fc := h.waitAsset(asset, 5*time.Minute)
			if status != "ready" {
				t.Fatalf("asset %s %s", status, fc)
			}
			pr := netsim.Profiles[tc.profile]
			stats, ls := c.Stats(), h.link.Stats()
			goodput := float64(st.Size()*8) / el.Seconds() / 1000
			t.Logf("%s: %d bytes in %s → %.0f kbps of %d kbps uplink (%.0f%%), retries=%d resets=%d stalls=%d maxConc=%d",
				tc.profile, st.Size(), el.Round(time.Millisecond), goodput, pr.UpKbps, 100*goodput/float64(pr.UpKbps), stats.Retries, ls.Resets, ls.Stalls, stats.MaxConcurrency)
			if len(samples) == 0 {
				t.Fatal("no progress events")
			}
			last := samples[len(samples)-1]
			if last.Uploaded != st.Size() {
				t.Fatalf("progress ended at %d", last.Uploaded)
			}
			record(t, map[string]any{"profile": tc.profile, "bytes": st.Size(), "seconds": el.Seconds(), "goodputKbps": goodput, "uplinkKbps": pr.UpKbps,
				"linkUtilisation": goodput / float64(pr.UpKbps), "clientRetries": stats.Retries, "connResets": ls.Resets, "lossStalls": ls.Stalls,
				"partSizesMiB": mib(stats.PartSizes), "maxConcurrency": stats.MaxConcurrency, "assetStatus": status})
		})
	}
}

func mib(s []int64) []float64 {
	out := make([]float64, len(s))
	for i, v := range s {
		out[i] = float64(v) / (1 << 20)
	}
	return out
}

// Wi-Fi → LTE handover with a 4 s dead zone in the middle of an upload.
func TestHandoverDuringUpload(t *testing.T) {
	h := newHarness(t, "wifi")
	h.startWorker()
	const size = 48 << 20
	src := randomFile(t, size)
	c := h.client(mediaclient.Options{InitialPart: 8 << 20})
	ctx := context.Background()
	s, err := c.Create(ctx, h.uploadGrant(uuid.NewString(), "video", size), "video", "video/mp4", "h.mp4", size)
	if err != nil {
		t.Fatal(err)
	}
	// Start on Wi-Fi but throttle so the handover happens mid-transfer.
	h.link.SetProfile(netsim.Profile{Name: "wifi-slow", RTT: 20 * time.Millisecond, UpKbps: 16000, DownKbps: 40000})
	done := make(chan struct{})
	go func() {
		time.Sleep(6 * time.Second)
		h.link.Handover(4*time.Second, netsim.Profiles["4g-typ"])
		close(done)
	}()
	start := time.Now()
	asset, err := c.Upload(ctx, s, src)
	if err != nil {
		t.Fatal(err)
	}
	<-done
	st := c.Stats()
	waste := st.BytesSent - size
	t.Logf("handover: %s total, %d bytes resent (%.1f%%), retries=%d", time.Since(start).Round(time.Millisecond), waste, 100*float64(waste)/size, st.Retries)
	if waste > 3*(16<<20) {
		t.Fatalf("handover caused %d wasted bytes", waste)
	}
	if status, fc := h.waitAsset(asset, time.Minute); status != "rejected" || fc != "unsupported_format" {
		t.Fatalf("integrity check did not pass: %s/%s", status, fc)
	}
	record(t, map[string]any{"bytes": size, "seconds": time.Since(start).Seconds(), "resentBytes": waste, "retries": st.Retries, "blackoutSeconds": 4})
}

// Five concurrent complete calls (e.g. user double-taps, client retries after
// a timeout) must produce exactly one asset and one processing job.
func TestCompleteIsIdempotent(t *testing.T) {
	h := newHarness(t, "unshaped")
	const size = 6 << 20
	src := randomFile(t, size)
	c := h.client(mediaclient.Options{})
	ctx := context.Background()
	s, _ := c.Create(ctx, h.uploadGrant(uuid.NewString(), "video", size), "video", "video/mp4", "x.mp4", size)
	if _, err := c.Upload(ctx, s, src); err != nil {
		t.Fatal(err)
	}
	ids := make(chan string, 5)
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, err := h.svc.Complete(ctx, s.UploadID, s.SessionToken)
			if err != nil {
				t.Error(err)
			}
			ids <- a.ID
		}()
	}
	wg.Wait()
	close(ids)
	seen := map[string]bool{}
	for id := range ids {
		seen[id] = true
	}
	var jobs int
	h.db.QueryRow(ctx, `SELECT count(*) FROM media.jobs j JOIN media.uploads u ON u.asset_id = j.asset_id WHERE u.id = $1`, s.UploadID).Scan(&jobs)
	if len(seen) != 1 || jobs != 1 {
		t.Fatalf("assets=%d jobs=%d", len(seen), jobs)
	}
	// Retrying create with the same grant returns the same session (lost-response safety).
	record(t, map[string]any{"concurrentCompletes": 5, "distinctAssets": len(seen), "jobs": jobs})
}

func TestCreateIsIdempotentPerGrant(t *testing.T) {
	h := newHarness(t, "unshaped")
	c := h.client(mediaclient.Options{})
	g := h.uploadGrant(uuid.NewString(), "short", 50<<20)
	a, err1 := c.Create(context.Background(), g, "short", "video/mp4", "a.mp4", 10<<20)
	b, err2 := c.Create(context.Background(), g, "short", "video/mp4", "a.mp4", 10<<20)
	if err1 != nil || err2 != nil || a.UploadID != b.UploadID || a.SessionToken != b.SessionToken {
		t.Fatalf("not idempotent: %v %v %+v %+v", err1, err2, a, b)
	}
}
