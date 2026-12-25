package media_test

// The visual check inside the real processing pipeline: real FFmpeg samples the frames,
// a stand-in for the vision model answers, and the verdict has to arrive in the receipt.

import (
	"bytes"
	"context"
	"errors"
	"image/jpeg"
	"io"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/beginity/backend/internal/media"
	"github.com/beginity/backend/internal/media/mediaclient"
	"github.com/google/uuid"
)

// fakeVision records what it was shown and answers per kind of upload.
type fakeVision struct {
	mu      sync.Mutex
	answers map[string]media.VisualVerdict
	down    bool
	seen    map[string][][]byte
}

func (f *fakeVision) Check(_ context.Context, kind string, frames [][]byte) (media.VisualVerdict, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.seen == nil {
		f.seen = map[string][][]byte{}
	}
	f.seen[kind] = frames
	if f.down {
		return media.VisualVerdict{}, errors.New("vision model unreachable")
	}
	if v, ok := f.answers[kind]; ok {
		return v, nil
	}
	return media.VisualVerdict{Decision: "allow", Model: "fake-vision"}, nil
}

func (f *fakeVision) frames(kind string) [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seen[kind]
}

func fetchAuth(t *testing.T, url, auth string) []byte {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("Authorization", auth)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return b
}

func TestVisualCheckVerdictTravelsInTheReceipt(t *testing.T) {
	h := newHarness(t, "unshaped")
	vision := &fakeVision{answers: map[string]media.VisualVerdict{
		"image": {Decision: "review", Category: "swimwear", Reason: "Revealing clothing, not sure it fits.", Model: "fake-vision"},
		"short": {Decision: "block", Category: "sexual", Reason: "Sexual content is not allowed.", Model: "fake-vision"},
	}}
	h.proc.Visual = vision
	h.startWorker()
	ctx := context.Background()
	user := uuid.NewString()

	// upload sends a file through the real pipeline and returns the asset, its stored
	// verdict and the receipt the uploader is handed.
	type result struct {
		asset, check, category string
		receiptReview, reason  string
		rawStatus              []byte
	}
	upload := func(kind, ctype, path string) result {
		t.Helper()
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		c := h.client(mediaclient.Options{})
		s, err := c.Create(ctx, h.uploadGrant(user, kind, 1<<30), kind, ctype, "f", st.Size())
		if err != nil {
			t.Fatal(err)
		}
		asset, err := c.Upload(ctx, s, path)
		if err != nil {
			t.Fatal(err)
		}
		if status, fc := h.waitAsset(asset, 2*time.Minute); status != "ready" {
			t.Fatalf("%s upload: %s %s", kind, status, fc)
		}
		r := result{asset: asset}
		var check, category *string
		if err := h.db.QueryRow(ctx, `SELECT visual_check, visual_category FROM media.assets WHERE id = $1`, asset).Scan(&check, &category); err != nil {
			t.Fatal(err)
		}
		if check != nil {
			r.check, r.category = *check, *category
		}
		var status struct {
			Asset struct{ Receipt string } `json:"asset"`
		}
		getJSON(t, h.apiURL+"/v1/uploads/"+s.UploadID, "Upload "+s.SessionToken, &status)
		rc, err := h.receipt.Verify(status.Asset.Receipt)
		if err != nil || rc.AssetID != asset {
			t.Fatalf("%s receipt: %+v %v", kind, rc, err)
		}
		r.receiptReview, r.reason = rc.Review, rc.ReviewReason
		r.rawStatus = fetchAuth(t, h.apiURL+"/v1/uploads/"+s.UploadID, "Upload "+s.SessionToken)
		return r
	}

	// A picture the model is unsure about: processed as usual, marked for review, and the
	// receipt says so. The client-facing status says nothing about it.
	photo := ffmpegFixture(t, "beach.jpg", "-f", "lavfi", "-i", "testsrc2=size=2400x1600", "-frames:v", "1")
	img := upload("image", "image/jpeg", photo)
	if img.check != "review" || img.category != "swimwear" || img.receiptReview != "review" || img.reason == "" {
		t.Fatalf("held picture: %+v", img)
	}
	if bytes.Contains(img.rawStatus, []byte("swimwear")) || bytes.Contains(img.rawStatus, []byte("visual")) {
		t.Fatalf("the verdict leaked into the client status: %s", img.rawStatus)
	}
	// The model was shown the picture itself, as a JPEG scaled down to 768 px.
	shown := vision.frames("image")
	if len(shown) != 1 {
		t.Fatalf("a picture is one frame, got %d", len(shown))
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(shown[0]))
	if err != nil || cfg.Width != 768 || cfg.Height != 512 {
		t.Fatalf("frame sent to the model: %dx%d %v", cfg.Width, cfg.Height, err)
	}

	// A video the model refuses: frames are sampled across its length, and the refusal
	// reaches the core API through the receipt (the core API decides what happens next).
	clip := videoFixture(t, "clip.mp4", 640, 360, 8, 800)
	vid := upload("short", "video/mp4", clip)
	if vid.check != "block" || vid.receiptReview != "block" {
		t.Fatalf("refused video: %+v", vid)
	}
	frames := vision.frames("short")
	if len(frames) != 4 {
		t.Fatalf("an 8 second clip should be sampled 4 times, got %d", len(frames))
	}
	for i, f := range frames {
		if c, err := jpeg.DecodeConfig(bytes.NewReader(f)); err != nil || c.Width != 640 {
			t.Fatalf("frame %d: %+v %v", i, c, err)
		}
	}
	if bytes.Equal(frames[0], frames[3]) {
		t.Fatal("the first and last sample are the same frame: the video was not sampled across its length")
	}

	// A clean upload carries no review in its receipt.
	vision.answers = map[string]media.VisualVerdict{}
	clean := upload("avatar", "image/jpeg", photo)
	if clean.check != "allow" || clean.receiptReview != "" {
		t.Fatalf("clean picture: %+v", clean)
	}

	// The model is down: the uploader did nothing wrong, so the upload still completes,
	// set aside for a person.
	vision.down = true
	unchecked := upload("banner", "image/jpeg", photo)
	if unchecked.check != "review" || unchecked.category != "unchecked" || unchecked.receiptReview != "review" {
		t.Fatalf("model down: %+v", unchecked)
	}
	// Unless the deployment chose to let uploads through while the model is away.
	h.proc.VisualAllowsOnFailure = true
	passed := upload("banner", "image/jpeg", photo)
	if passed.check != "" || passed.receiptReview != "" {
		t.Fatalf("model down, allow on failure: %+v", passed)
	}
	h.proc.VisualAllowsOnFailure, vision.down = false, false

	// Audio has nothing to look at: the model is not asked.
	audio := ffmpegFixture(t, "talk.m4a", "-f", "lavfi", "-i", "sine=frequency=220:sample_rate=48000", "-t", "5", "-c:a", "aac")
	pod := upload("podcast", "audio/mp4", audio)
	if pod.check != "" || pod.receiptReview != "" || vision.frames("podcast") != nil {
		t.Fatalf("podcast: %+v", pod)
	}
	record(t, map[string]any{"pictureFrames": 1, "eightSecondClipFrames": len(frames), "frameLongSidePx": 768})
}

// The model being away must never fail an upload. It waits in the queue and completes
// when the model answers; after a long outage it is finished unchecked and caught up later.
func TestUploadsWaitForTheVisionModelAndNothingFails(t *testing.T) {
	h := newHarness(t, "unshaped")
	vision := &fakeVision{answers: map[string]media.VisualVerdict{
		"image": {Decision: "review", Category: "swimwear", Reason: "Revealing clothing.", Model: "fake-vision"},
	}, down: true}
	h.proc.Visual = vision
	h.proc.VisualWait = 10 * time.Minute
	h.proc.VisualRetry = time.Second
	h.startWorker()
	ctx := context.Background()
	user := uuid.NewString()
	photo := ffmpegFixture(t, "beach.jpg", "-f", "lavfi", "-i", "testsrc2=size=2400x1600", "-frames:v", "1")
	job := func(asset string) (status string, attempts int, lastErr string) {
		t.Helper()
		var le *string
		if err := h.db.QueryRow(ctx, `SELECT status, attempts, last_error FROM media.jobs WHERE asset_id = $1`, asset).Scan(&status, &attempts, &le); err != nil {
			t.Fatal(err)
		}
		if le != nil {
			lastErr = *le
		}
		return
	}
	assetStatus := func(asset string) (status, check, category string) {
		t.Helper()
		var c, cat *string
		if err := h.db.QueryRow(ctx, `SELECT status, visual_check, visual_category FROM media.assets WHERE id = $1`, asset).Scan(&status, &c, &cat); err != nil {
			t.Fatal(err)
		}
		if c != nil {
			check, category = *c, *cat
		}
		return
	}

	// ---- The model is away: the upload waits. It is not failed, and no attempt is used up. ----
	asset := h.uploadFile(user, "image", "image/jpeg", photo)
	time.Sleep(6 * time.Second) // several retries' worth
	if st, check, _ := assetStatus(asset); st != "processing" || check != "" {
		t.Fatalf("while the model is away the upload must keep waiting, got %s / %q", st, check)
	}
	st, attempts, lastErr := job(asset)
	if st == "dead" || attempts > 1 || lastErr != "a moderation model is not answering" {
		t.Fatalf("waiting job: status %s, attempts %d, last error %q", st, attempts, lastErr)
	}
	// ---- The model is back: the same upload completes with its real verdict. ----
	vision.mu.Lock()
	vision.down = false
	vision.mu.Unlock()
	if st, fc := h.waitAsset(asset, 30*time.Second); st != "ready" {
		t.Fatalf("after the model returned: %s %s", st, fc)
	}
	if _, check, category := assetStatus(asset); check != "review" || category != "swimwear" {
		t.Fatalf("verdict after waiting: %s / %s", check, category)
	}
	if _, attempts, _ := job(asset); attempts != 1 {
		t.Fatalf("waiting used up attempts: %d", attempts)
	}

	// ---- A long outage: past VisualWait the upload is finished "unchecked"... ----
	vision.mu.Lock()
	vision.down = true
	vision.mu.Unlock()
	h.proc.VisualWait = time.Millisecond
	late := h.uploadFile(user, "image", "image/jpeg", photo)
	if st, fc := h.waitAsset(late, 30*time.Second); st != "ready" {
		t.Fatalf("an upload that outwaited the model must still complete: %s %s", st, fc)
	}
	if _, check, category := assetStatus(late); check != "review" || category != "unchecked" {
		t.Fatalf("outwaited upload: %s / %s", check, category)
	}
	// The core API can ask what the verdict is, with the owner's manage grant and nothing less.
	review := func(asset, grantToken string) (code int, check, category string) {
		var out struct{ Check, Category, Reason string }
		code = getJSON(t, h.apiURL+"/v1/assets/"+asset+"/review", "Bearer "+grantToken, &out)
		return code, out.Check, out.Category
	}
	if code, check, category := review(late, h.manageGrant(user, late)); code != 200 || check != "review" || category != "unchecked" {
		t.Fatalf("review endpoint: %d %s/%s", code, check, category)
	}
	if code, _, _ := review(late, h.manageGrant(uuid.NewString(), late)); code != 404 {
		t.Fatalf("someone else's grant read the verdict: %d", code)
	}
	if code, _, _ := review(late, h.playGrant(user, late)); code != 401 {
		t.Fatalf("a play grant read the verdict: %d", code)
	}
	// One more outwaited upload whose file has since gone missing: it must not hold up the rest.
	broken := h.uploadFile(user, "image", "image/jpeg", photo)
	if st, fc := h.waitAsset(broken, 30*time.Second); st != "ready" {
		t.Fatalf("%s %s", st, fc)
	}
	if _, err := h.db.Exec(ctx, `UPDATE media.assets SET source_key = 'src/does-not-exist', updated_at = now() - interval '1 hour' WHERE id = $1`, broken); err != nil {
		t.Fatal(err)
	}
	// ---- ...and is looked at as soon as the model is back, without anyone asking. ----
	if _, err := h.proc.RecheckUnchecked(ctx); err != nil {
		t.Fatalf("recheck while the model is away: %v", err)
	}
	if _, _, category := assetStatus(late); category != "unchecked" {
		t.Fatalf("a failed recheck changed the verdict to %s", category)
	}
	vision.mu.Lock()
	vision.down = false
	vision.mu.Unlock()
	time.Sleep(1100 * time.Millisecond) // let the "leave the model alone" pause pass
	n, err := h.proc.RecheckUnchecked(ctx)
	if err != nil || n < 1 {
		t.Fatalf("recheck once the model is back: %d %v", n, err)
	}
	if code, check, category := review(late, h.manageGrant(user, late)); code != 200 || check != "review" || category != "swimwear" {
		t.Fatalf("verdict after the recheck: %d %s/%s", code, check, category)
	}
	// The broken one went to staff instead of blocking the queue or being retried for ever.
	if _, check, category := assetStatus(broken); check != "review" || category != "unsure" {
		t.Fatalf("upload whose file is missing: %s / %s", check, category)
	}
	// Nothing is left to catch up on.
	if n, _ := h.proc.RecheckUnchecked(ctx); n != 0 {
		t.Fatalf("recheck found %d more", n)
	}
	record(t, map[string]any{"waitedWithoutFailing": true, "attemptsUsedWhileWaiting": 0})
}
