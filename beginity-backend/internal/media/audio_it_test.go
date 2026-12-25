package media_test

// The audio check inside the real processing pipeline: real FFmpeg extracts the sound,
// a stand-in for the speech and text models answers, and the verdict has to arrive in the
// receipt, wait for a model that is away, and catch up after a long outage.

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/beginity/backend/internal/media"
	"github.com/google/uuid"
)

// fakeEars records the recordings it was handed and answers per kind of upload.
type fakeEars struct {
	mu      sync.Mutex
	answers map[string]media.VisualVerdict
	down    bool
	pings   int
	heard   map[string][]wavInfo
}

type wavInfo struct {
	rate, channels int
	seconds        float64
}

func (f *fakeEars) Check(_ context.Context, kind string, wavs []string, piece time.Duration) (media.VisualVerdict, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return media.VisualVerdict{}, errors.New("audio model unreachable")
	}
	if f.heard == nil {
		f.heard = map[string][]wavInfo{}
	}
	var infos []wavInfo
	for _, w := range wavs {
		b, err := os.ReadFile(w)
		if err != nil || len(b) < 44 || string(b[:4]) != "RIFF" {
			return media.VisualVerdict{}, errors.New("not a WAV file")
		}
		rate := int(binary.LittleEndian.Uint32(b[24:]))
		infos = append(infos, wavInfo{rate: rate, channels: int(binary.LittleEndian.Uint16(b[22:])), seconds: float64(len(b)-44) / float64(rate*2)})
	}
	f.heard[kind] = infos
	if v, ok := f.answers[kind]; ok {
		return v, nil
	}
	return media.VisualVerdict{Decision: "allow", Model: "fake-ears"}, nil
}

func (f *fakeEars) Ping(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pings++
	if f.down {
		return errors.New("audio model unreachable")
	}
	return nil
}

func (f *fakeEars) set(down bool) {
	f.mu.Lock()
	f.down = down
	f.mu.Unlock()
}

func (f *fakeEars) recordings(kind string) []wavInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.heard[kind]
}

func (h *harness) verdict(asset string) (status, check, category, reason string) {
	h.t.Helper()
	var c, cat, r *string
	if err := h.db.QueryRow(context.Background(), `SELECT status, visual_check, visual_category, visual_reason FROM media.assets WHERE id = $1`, asset).Scan(&status, &c, &cat, &r); err != nil {
		h.t.Fatal(err)
	}
	if c != nil {
		check, category, reason = *c, *cat, *r
	}
	return
}

func (h *harness) ready(asset string) {
	h.t.Helper()
	if st, fc := h.waitAsset(asset, 3*time.Minute); st != "ready" {
		h.t.Fatalf("upload did not complete: %s %s", st, fc)
	}
}

func TestAudioCheckListensToPodcastsAndSoundtracks(t *testing.T) {
	h := newHarness(t, "unshaped")
	ears := &fakeEars{answers: map[string]media.VisualVerdict{
		"podcast": {Decision: "block", Category: "gambling", Reason: "Between 5:00 and 10:00: The recording advertises betting tips.", Model: "fake-ears"},
	}}
	eyes := &fakeVision{}
	h.proc.Audio, h.proc.Visual = ears, eyes
	h.startWorker()
	user := uuid.NewString()

	// A podcast episode a little over five minutes long: the whole recording reaches the
	// model as 16 kHz mono WAV, cut into five-minute pieces.
	episode := ffmpegFixture(t, "episode-320s.m4a", "-f", "lavfi", "-i", "sine=frequency=220:sample_rate=48000", "-t", "320", "-ac", "2", "-c:a", "aac", "-b:a", "64k")
	pod := h.uploadFile(user, "podcast", "audio/mp4", episode)
	h.ready(pod)
	if _, check, category, reason := h.verdict(pod); check != "block" || category != "gambling" || reason == "" {
		t.Fatalf("refused podcast: %s / %s / %q", check, category, reason)
	}
	got := ears.recordings("podcast")
	if len(got) != 2 {
		t.Fatalf("320 seconds should be heard as 2 pieces, got %d", len(got))
	}
	for i, w := range got {
		if w.rate != 16000 || w.channels != 1 {
			t.Fatalf("piece %d is %d Hz, %d channels; the model needs 16 kHz mono", i, w.rate, w.channels)
		}
	}
	if got[0].seconds < 299 || got[0].seconds > 301 || got[1].seconds < 18 || got[1].seconds > 22 {
		t.Fatalf("piece lengths: %.1fs and %.1fs", got[0].seconds, got[1].seconds)
	}
	// The core API can read the verdict, as it can a visual one.
	code, check, _ := reviewOf(t, h, pod, h.manageGrant(user, pod))
	if code != 200 || check != "block" {
		t.Fatalf("review endpoint for a podcast: %d %s", code, check)
	}

	// A video is both looked at and listened to. Clean picture, sound a person must hear:
	// the stricter answer is the upload's answer.
	ears.answers = map[string]media.VisualVerdict{"short": {Decision: "review", Category: "politics", Reason: "Politics comes up; the intent is unclear.", Model: "fake-ears"}}
	clip := videoFixture(t, "clip.mp4", 640, 360, 8, 800)
	vid := h.uploadFile(user, "short", "video/mp4", clip)
	h.ready(vid)
	if _, check, category, _ := h.verdict(vid); check != "review" || category != "politics" {
		t.Fatalf("video with doubtful sound: %s / %s", check, category)
	}
	if len(eyes.frames("short")) == 0 || len(ears.recordings("short")) != 1 {
		t.Fatalf("a video with sound must be both looked at and listened to")
	}

	// A picture that is already refused is not listened to: there is nothing to add.
	ears.mu.Lock()
	ears.heard = nil
	ears.mu.Unlock()
	eyes.mu.Lock()
	eyes.answers = map[string]media.VisualVerdict{"short": {Decision: "block", Category: "sexual", Reason: "Sexual content is not allowed.", Model: "fake-vision"}}
	eyes.mu.Unlock()
	refused := h.uploadFile(user, "short", "video/mp4", videoFixture(t, "clip2.mp4", 640, 360, 6, 800))
	h.ready(refused)
	if _, check, category, _ := h.verdict(refused); check != "block" || category != "sexual" || ears.recordings("short") != nil {
		t.Fatalf("refused picture: %s / %s, listened: %v", check, category, ears.recordings("short"))
	}
	eyes.mu.Lock()
	eyes.answers = nil
	eyes.mu.Unlock()

	// A video with no sound and a photo have nothing to listen to.
	silent := ffmpegFixture(t, "silent.mp4", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=30", "-t", "5", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p")
	mute := h.uploadFile(user, "video", "video/mp4", silent)
	h.ready(mute)
	photo := ffmpegFixture(t, "beach.jpg", "-f", "lavfi", "-i", "testsrc2=size=2400x1600", "-frames:v", "1")
	pic := h.uploadFile(user, "image", "image/jpeg", photo)
	h.ready(pic)
	if _, check, _, _ := h.verdict(mute); check != "allow" || ears.recordings("video") != nil || ears.recordings("image") != nil {
		t.Fatalf("silent video: %s, listened to video %v, to image %v", check, ears.recordings("video"), ears.recordings("image"))
	}

	// Clean sound and a clean picture: nothing in the receipt.
	ears.answers = nil
	clean := h.uploadFile(user, "short", "video/mp4", videoFixture(t, "clip3.mp4", 640, 360, 6, 800))
	h.ready(clean)
	if _, check, _, _ := h.verdict(clean); check != "allow" {
		t.Fatalf("clean video: %s", check)
	}
	record(t, map[string]any{"podcastSeconds": 320, "piecesHeard": len(got), "sampleRateHz": 16000})
}

func reviewOf(t *testing.T, h *harness, asset, grantToken string) (code int, check, category string) {
	var out struct{ Check, Category, Reason string }
	code = getJSON(t, h.apiURL+"/v1/assets/"+asset+"/review", "Bearer "+grantToken, &out)
	return code, out.Check, out.Category
}

// The audio model being away must never fail an upload either: it waits, completes when
// the model answers, and after a long outage is finished unchecked and caught up later.
func TestUploadsWaitForTheAudioModelAndNothingFails(t *testing.T) {
	h := newHarness(t, "unshaped")
	ears := &fakeEars{down: true, answers: map[string]media.VisualVerdict{
		"podcast": {Decision: "review", Category: "politics", Reason: "Politics comes up.", Model: "fake-ears"},
	}}
	eyes := &fakeVision{}
	h.proc.Audio, h.proc.Visual = ears, eyes
	h.proc.VisualWait = 10 * time.Minute
	h.proc.VisualRetry = time.Second
	h.startWorker()
	ctx := context.Background()
	user := uuid.NewString()
	// Earlier tests share this database; what they left unchecked is not this test's business.
	if _, err := h.db.Exec(ctx, `UPDATE media.assets SET visual_category = 'unsure' WHERE visual_category = 'unchecked'`); err != nil {
		t.Fatal(err)
	}
	talk := ffmpegFixture(t, "talk.m4a", "-f", "lavfi", "-i", "sine=frequency=220:sample_rate=48000", "-t", "5", "-c:a", "aac")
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

	// ---- The model is away: the episode waits. It is not failed, and no attempt is used up. ----
	pod := h.uploadFile(user, "podcast", "audio/mp4", talk)
	time.Sleep(6 * time.Second)
	if st, check, _, _ := h.verdict(pod); st != "processing" || check != "" {
		t.Fatalf("while the model is away the episode must keep waiting, got %s / %q", st, check)
	}
	if st, attempts, lastErr := job(pod); st == "dead" || attempts > 1 || lastErr == "" {
		t.Fatalf("waiting job: status %s, attempts %d, last error %q", st, attempts, lastErr)
	}
	// A picture needs no audio model, so it does not wait for one.
	photo := ffmpegFixture(t, "beach.jpg", "-f", "lavfi", "-i", "testsrc2=size=2400x1600", "-frames:v", "1")
	pic := h.uploadFile(user, "image", "image/jpeg", photo)
	h.ready(pic)

	// ---- The model is back: the same episode completes with its real verdict. ----
	ears.set(false)
	h.ready(pod)
	if _, check, category, _ := h.verdict(pod); check != "review" || category != "politics" {
		t.Fatalf("verdict after waiting: %s / %s", check, category)
	}
	if _, attempts, _ := job(pod); attempts != 1 {
		t.Fatalf("waiting used up attempts: %d", attempts)
	}

	// ---- A long outage: past the wait, uploads are finished "unchecked"... ----
	ears.set(true)
	h.proc.VisualWait = time.Millisecond
	late := h.uploadFile(user, "podcast", "audio/mp4", talk)
	h.ready(late)
	if _, check, category, _ := h.verdict(late); check != "review" || category != "unchecked" {
		t.Fatalf("outwaited episode: %s / %s", check, category)
	}
	// A video whose picture passed but whose sound nobody could listen to is unchecked too.
	clip := h.uploadFile(user, "short", "video/mp4", videoFixture(t, "clip.mp4", 640, 360, 8, 800))
	h.ready(clip)
	if _, check, category, _ := h.verdict(clip); check != "review" || category != "unchecked" {
		t.Fatalf("video seen but not heard: %s / %s", check, category)
	}
	// ---- ...and stay that way while the model is still away, without being downloaded. ----
	before := len(ears.recordings("podcast"))
	if n, err := h.proc.RecheckUnchecked(ctx); err != nil || n != 0 {
		t.Fatalf("recheck while the model is away: %d %v", n, err)
	}
	if _, _, category, _ := h.verdict(late); category != "unchecked" || len(ears.recordings("podcast")) != before {
		t.Fatalf("a recheck with the model away changed something: %s", category)
	}
	// ---- The model is back: both are listened to without anyone asking. ----
	ears.set(false)
	ears.mu.Lock()
	ears.answers["short"] = media.VisualVerdict{Decision: "block", Category: "gambling", Reason: "The video advertises betting tips.", Model: "fake-ears"}
	ears.mu.Unlock()
	time.Sleep(1100 * time.Millisecond) // let the "leave the model alone" pause pass
	if n, err := h.proc.RecheckUnchecked(ctx); err != nil || n != 2 {
		t.Fatalf("recheck once the model is back: %d %v", n, err)
	}
	if _, check, category, _ := h.verdict(late); check != "review" || category != "politics" {
		t.Fatalf("episode after the recheck: %s / %s", check, category)
	}
	if _, check, category, _ := h.verdict(clip); check != "block" || category != "gambling" {
		t.Fatalf("video after the recheck: %s / %s", check, category)
	}
	if n, _ := h.proc.RecheckUnchecked(ctx); n != 0 {
		t.Fatalf("recheck found %d more", n)
	}
	record(t, map[string]any{"waitedWithoutFailing": true, "caughtUpAfterOutage": 2})
}
