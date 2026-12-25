package media_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/beginity/backend/internal/media"
	"github.com/beginity/backend/internal/media/mediaclient"
	"github.com/google/uuid"
)

func (h *harness) uploadFile(user, kind, ctype, path string) string {
	h.t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		h.t.Fatal(err)
	}
	c := h.client(mediaclient.Options{})
	s, err := c.Create(context.Background(), h.uploadGrant(user, kind, 1<<30), kind, ctype, filepath.Base(path), st.Size())
	if err != nil {
		h.t.Fatal(err)
	}
	asset, err := c.Upload(context.Background(), s, path)
	if err != nil {
		h.t.Fatal(err)
	}
	return asset
}

func fetch(t *testing.T, u string) []byte {
	res, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("GET %s: %d", u[:min(len(u), 80)], res.StatusCode)
	}
	b, _ := io.ReadAll(res.Body)
	return b
}

// Podcast: two-pass EBU R128 normalization to -16 LUFS; verified by measuring
// the published HLS output with FFmpeg's ebur128 meter.
func TestPodcastLoudnessNormalization(t *testing.T) {
	h := newHarness(t, "unshaped")
	h.startWorker()
	// A quiet recording (-35 dBFS tone with a louder middle section).
	src := ffmpegFixture(t, "quiet-podcast.m4a", "-f", "lavfi", "-i",
		"sine=frequency=220:sample_rate=44100:duration=40,volume='if(between(t,15,25),0.08,0.02)':eval=frame", "-c:a", "aac", "-b:a", "96k")
	user := uuid.NewString()
	asset := h.uploadFile(user, "podcast", "audio/mp4", src)
	if status, fc := h.waitAsset(asset, 2*time.Minute); status != "ready" {
		t.Fatalf("%s %s", status, fc)
	}
	var pb struct {
		HLS        string `json:"hlsUrl"`
		Renditions []struct {
			Name      string `json:"name"`
			Bandwidth int    `json:"bandwidth"`
		} `json:"renditions"`
	}
	getJSON(t, h.apiURL+"/v1/assets/"+asset+"/playback", "Bearer "+h.playGrant(user, asset), &pb)
	if len(pb.Renditions) != 2 {
		t.Fatalf("renditions %+v", pb.Renditions)
	}
	measure := func(args ...string) float64 {
		out, _ := exec.Command("ffmpeg", append(append([]string{"-nostats", "-hide_banner"}, args...), "-af", "ebur128", "-f", "null", "-")...).CombinedOutput()
		m := regexp.MustCompile(`I:\s+(-?[0-9.]+) LUFS`).FindAllStringSubmatch(string(out), -1)
		if len(m) == 0 {
			t.Fatalf("no loudness reading: %s", truncate(string(out), 300))
		}
		v, _ := strconv.ParseFloat(m[len(m)-1][1], 64)
		return v
	}
	before := measure("-i", src)
	// Read the published HLS (via playlist rewritten with presigned URLs).
	master := string(fetch(t, pb.HLS))
	var variant string
	for _, l := range strings.Split(master, "\n") {
		if strings.HasPrefix(l, "http") && strings.Contains(l, "/a128/") {
			variant = l
		}
	}
	dir := t.TempDir()
	pl := string(fetch(t, variant))
	var files []string
	initRe := regexp.MustCompile(`URI="([^"]+)"`)
	if m := initRe.FindStringSubmatch(pl); m != nil {
		files = append(files, m[1])
	}
	for _, l := range strings.Split(pl, "\n") {
		if strings.HasPrefix(l, "http") {
			files = append(files, l)
		}
	}
	joined := filepath.Join(dir, "a.mp4")
	f, _ := os.Create(joined)
	for _, u := range files {
		f.Write(fetch(t, u))
	}
	f.Close()
	after := measure("-i", joined)
	t.Logf("loudness before %.1f LUFS → after %.1f LUFS (target -16)", before, after)
	if after < -17.5 || after > -14.5 {
		t.Fatalf("normalized loudness %.1f outside -16±1.5", after)
	}
	record(t, map[string]any{"inputLUFS": before, "outputLUFS": after, "target": -16, "renditions": pb.Renditions})
}

// Avatar: EXIF/GPS stripped, re-encoded WebP variants, square crop.
func TestImageSanitization(t *testing.T) {
	h := newHarness(t, "unshaped")
	h.startWorker()
	plain := ffmpegFixture(t, "photo-plain.jpg", "-f", "lavfi", "-i", "testsrc2=size=1600x1200", "-frames:v", "1")
	// Inject a JPEG comment segment (FF FE) standing in for EXIF GPS data.
	jpg, _ := os.ReadFile(plain)
	payload := []byte("GPS 37.7749,-122.4194 secret-location")
	seg := append([]byte{0xFF, 0xFE, byte((len(payload) + 2) >> 8), byte(len(payload) + 2)}, payload...)
	src := filepath.Join(t.TempDir(), "photo.jpg")
	os.WriteFile(src, append(append(append([]byte{}, jpg[:2]...), seg...), jpg[2:]...), 0o600)
	raw, _ := os.ReadFile(src)
	if !strings.Contains(string(raw), "secret-location") {
		t.Fatal("fixture lacks metadata")
	}
	user := uuid.NewString()
	asset := h.uploadFile(user, "avatar", "image/jpeg", src)
	if status, fc := h.waitAsset(asset, time.Minute); status != "ready" {
		t.Fatalf("%s %s", status, fc)
	}
	var pb struct {
		Images []struct {
			Name          string `json:"name"`
			URL           string `json:"url"`
			Width, Height int
		} `json:"images"`
	}
	getJSON(t, h.apiURL+"/v1/assets/"+asset+"/playback", "Bearer "+h.playGrant(user, asset), &pb)
	if len(pb.Images) != 2 {
		t.Fatalf("variants %+v", pb.Images)
	}
	for _, im := range pb.Images {
		b := fetch(t, im.URL)
		if strings.Contains(string(b), "secret-location") || string(b[8:12]) != "WEBP" || im.Width != im.Height {
			t.Fatalf("variant %s not sanitized/square: %dx%d", im.Name, im.Width, im.Height)
		}
	}
	record(t, map[string]any{"variants": pb.Images, "metadataStripped": true})
}

// Hostile and invalid inputs are rejected without being decoded as something else.
func TestMaliciousAndInvalidMedia(t *testing.T) {
	h := newHarness(t, "unshaped")
	h.startWorker()
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(content), 0o600)
		return p
	}
	// SSRF attempt: an HLS playlist pointing at cloud metadata, renamed .mp4.
	// It must never be demuxed as HLS, so FFmpeg never opens the URL.
	marker := filepath.Join(dir, "ssrf-hit")
	ssrf := write("evil.mp4", strings.Repeat("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\nhttp://169.254.169.254/latest/meta-data/\nfile://"+marker+"\n", 400000))
	html := write("page.png", strings.Repeat("<html><script>alert(1)</script></html>", 200000))
	long := ffmpegFixture(t, "long-short.mp4", "-f", "lavfi", "-i", "testsrc2=size=96x96:rate=10", "-t", "190", "-c:v", "libx264", "-preset", "ultrafast")
	cases := []struct{ name, kind, ctype, path, want string }{
		{"hls playlist disguised as mp4 (SSRF)", "short", "video/mp4", ssrf, "unsupported_format"},
		{"html disguised as png", "image", "image/png", html, "unsupported_format"},
		{"short longer than 3 minutes", "short", "video/mp4", long, "duration"},
	}
	results := map[string]string{}
	for _, tc := range cases {
		asset := h.uploadFile(uuid.NewString(), tc.kind, tc.ctype, tc.path)
		status, fc := h.waitAsset(asset, 2*time.Minute)
		results[tc.name] = status + "/" + fc
		if status != "rejected" || fc != tc.want {
			t.Errorf("%s: %s/%s", tc.name, status, fc)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("decoder touched a URL inside an uploaded playlist")
	}
	record(t, map[string]any{"cases": results})
}

// Bytes changed in storage after upload (bit rot, bucket compromise, a bug) are
// caught by the worker's per-part SHA-256 re-verification.
func TestIntegrityTamperDetected(t *testing.T) {
	h := newHarness(t, "unshaped")
	src := videoFixture(t, "integrity.mp4", 320, 240, 4, 800)
	asset := h.uploadFile(uuid.NewString(), "short", "video/mp4", src)
	// Simulate corruption: the recorded checksum no longer matches stored bytes.
	_, err := h.db.Exec(context.Background(), `UPDATE media.upload_parts SET sha256 = decode(repeat('00',32),'hex')
		WHERE upload_id = (SELECT id FROM media.uploads WHERE asset_id = $1)`, asset)
	if err != nil {
		t.Fatal(err)
	}
	h.startWorker()
	if status, fc := h.waitAsset(asset, time.Minute); status != "rejected" || fc != "integrity" {
		t.Fatalf("%s/%s", status, fc)
	}
	record(t, map[string]any{"verdict": "rejected/integrity"})
}

// Transient failures retry with backoff; exhausted jobs land in the dead-letter
// state; a crashed worker's lease expires and another worker takes over.
func TestQueueRetryDeadLetterAndLeaseRecovery(t *testing.T) {
	h := newHarness(t, "unshaped")
	ctx := context.Background()
	src := videoFixture(t, "queue.mp4", 320, 240, 3, 800)
	asset := h.uploadFile(uuid.NewString(), "short", "video/mp4", src)
	// Break storage access for this asset: point the source at a missing key (transient-looking error).
	h.db.Exec(ctx, `UPDATE media.assets SET source_key = 'src/missing/'||id WHERE id = $1`, asset)
	h.db.Exec(ctx, `UPDATE media.jobs SET max_attempts = 3 WHERE asset_id = $1`, asset)
	q := media.NewQueue(h.db, 2*time.Second)
	var attempts []string
	for i := 0; i < 3; i++ {
		var j *media.Job
		for j == nil {
			j, _ = q.Claim(ctx, "w1")
			if j == nil {
				h.db.Exec(ctx, `UPDATE media.jobs SET run_after = now() WHERE asset_id = $1`, asset) // skip backoff wait
				time.Sleep(50 * time.Millisecond)
			}
		}
		err := h.proc.Process(ctx, j.AssetID)
		dead, _ := q.Fail(ctx, j, err)
		var runAfter time.Time
		h.db.QueryRow(ctx, `SELECT run_after FROM media.jobs WHERE id = $1`, j.ID).Scan(&runAfter)
		attempts = append(attempts, fmt.Sprintf("attempt %d dead=%v backoff=%s", j.Attempts, dead, time.Until(runAfter).Round(time.Second)))
	}
	var jobStatus, assetStatus, fc string
	h.db.QueryRow(ctx, `SELECT j.status, a.status, coalesce(a.failure_code,'') FROM media.jobs j JOIN media.assets a ON a.id = j.asset_id WHERE a.id = $1`, asset).Scan(&jobStatus, &assetStatus, &fc)
	if jobStatus != "dead" || assetStatus != "failed" || fc != "processing_failed" {
		t.Fatalf("after retries: job=%s asset=%s fc=%s %v", jobStatus, assetStatus, fc, attempts)
	}
	// Operator fixes the cause and requeues from the dead-letter state.
	h.db.Exec(ctx, `UPDATE media.assets SET source_key = (SELECT object_key FROM media.uploads WHERE asset_id = $1) WHERE id = $1`, asset)
	if err := q.Requeue(ctx, uuidMust(asset)); err != nil {
		t.Fatal(err)
	}
	// Worker A claims and "crashes" (never acks). Lease expires; worker B finishes.
	ja, _ := q.Claim(ctx, "worker-a")
	if ja == nil {
		t.Fatal("no job after requeue")
	}
	time.Sleep(2500 * time.Millisecond)
	jb, _ := q.Claim(ctx, "worker-b")
	if jb == nil || jb.ID != ja.ID {
		t.Fatal("expired lease was not recovered")
	}
	if err := h.proc.Process(ctx, jb.AssetID); err != nil {
		t.Fatal(err)
	}
	q.Succeed(ctx, jb)
	var st string
	h.db.QueryRow(ctx, `SELECT status FROM media.assets WHERE id = $1`, asset).Scan(&st)
	if st != "ready" {
		t.Fatalf("asset %s after recovery", st)
	}
	if err := q.Extend(ctx, ja, "worker-a"); err == nil {
		t.Fatal("crashed worker could still extend a lease it lost")
	}
	record(t, map[string]any{"attempts": attempts, "deadLetter": jobStatus, "requeued": true, "leaseRecovered": true, "finalStatus": st})
}

func uuidMust(s string) uuid.UUID { u, _ := uuid.Parse(s); return u }

// Abandoned sessions are expired and their storage reclaimed; orphaned
// multipart uploads with no session are aborted.
func TestJanitorReclaimsAbandonedUploads(t *testing.T) {
	h := newHarness(t, "unshaped")
	ctx := context.Background()
	c := h.client(mediaclient.Options{})
	s, _ := c.Create(ctx, h.uploadGrant(uuid.NewString(), "video", 1<<30), "video", "video/mp4", "a.mp4", 20<<20)
	h.db.Exec(ctx, `UPDATE media.uploads SET expires_at = now() - interval '1 minute' WHERE id = $1`, s.UploadID)
	orphanKey := "src/orphan/" + uuid.NewString()
	orphanID, err := h.store.CreateMultipart(ctx, orphanKey, "application/octet-stream")
	if err != nil {
		t.Fatal(err)
	}
	j := &media.Janitor{DB: h.db, Store: h.store, Log: h.proc.Log, Metrics: h.metrics, OrphanAge: 0}
	expired, orphans, err := j.RunOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var key, s3id, status string
	h.db.QueryRow(ctx, `SELECT object_key, s3_upload_id, status FROM media.uploads WHERE id = $1`, s.UploadID).Scan(&key, &s3id, &status)
	_, e1 := h.store.ListParts(ctx, key, s3id)
	_, e2 := h.store.ListParts(ctx, orphanKey, orphanID)
	if status != "expired" || e1 != media.ErrNoSuchUpload || e2 != media.ErrNoSuchUpload || expired < 1 || orphans < 1 {
		t.Fatalf("status=%s expired=%d orphans=%d e1=%v e2=%v", status, expired, orphans, e1, e2)
	}
	// The expired session can no longer be used.
	if _, err := c.Status(ctx, s); err != nil {
		t.Fatal(err)
	}
	code, _ := h.do(call{method: "POST", path: "/v1/uploads/" + s.UploadID + "/complete", auth: "Upload " + s.SessionToken})
	if code != 409 {
		t.Fatalf("complete on expired: %d", code)
	}
	record(t, map[string]any{"expiredReclaimed": expired, "orphansAborted": orphans})
}
