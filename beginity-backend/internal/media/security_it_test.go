package media_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/beginity/backend/internal/grant"
	"github.com/beginity/backend/internal/media/mediaclient"
	"github.com/google/uuid"
)

type call struct {
	name, method, path, auth, body string
	want                           int
}

func (h *harness) do(c call) (int, string) {
	var body io.Reader
	if c.body != "" {
		body = strings.NewReader(c.body)
	}
	req, _ := http.NewRequest(c.method, h.apiURL+c.path, body)
	if c.body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.auth != "" {
		req.Header.Set("Authorization", c.auth)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// Authorization matrix: every protected operation, attacked as an outsider.
// Unknown and foreign objects must be indistinguishable (404), so ids cannot be probed.
func TestAuthorizationMatrix(t *testing.T) {
	h := newHarness(t, "unshaped")
	h.startWorker()
	ctx := context.Background()
	alice, mallory := uuid.NewString(), uuid.NewString()

	// Alice uploads and publishes a real video.
	src := videoFixture(t, "authz.mp4", 640, 360, 6, 1500)
	st, _ := os.Stat(src)
	c := h.client(mediaclient.Options{})
	s, err := c.Create(ctx, h.uploadGrant(alice, "short", 100<<20), "short", "video/mp4", "a.mp4", st.Size())
	if err != nil {
		t.Fatal(err)
	}
	asset, err := c.Upload(ctx, s, src)
	if err != nil {
		t.Fatal(err)
	}
	if status, fc := h.waitAsset(asset, 2*time.Minute); status != "ready" {
		t.Fatalf("%s %s", status, fc)
	}
	// Alice also has an upload in progress.
	s2, _ := c.Create(ctx, h.uploadGrant(alice, "video", 100<<20), "video", "video/mp4", "b.mp4", 20<<20)

	// Mallory has her own valid session, and grants from a key the service does not trust.
	ms, _ := c.Create(ctx, h.uploadGrant(mallory, "video", 100<<20), "video", "video/mp4", "m.mp4", 20<<20)
	_, evilPriv, _ := ed25519.GenerateKey(rand.Reader)
	evil, _ := grant.NewSigner("test-k1", evilPriv) // same key id, attacker key
	forgedUpload, _, _ := evil.Issue(grant.Claims{Subject: mallory, Scope: grant.ScopeUpload, Kind: "video", MaxBytes: 1 << 30}, time.Minute)
	forgedPlay, _, _ := evil.Issue(grant.Claims{Subject: mallory, Scope: grant.ScopePlay, AssetID: asset}, time.Minute)
	otherAsset := uuid.NewString()
	playOther := h.playGrant(mallory, otherAsset) // valid grant, different asset
	partBody := `{"parts":[{"partNumber":1,"size":5242880,"sha256":"` + base64.StdEncoding.EncodeToString(make([]byte, 32)) + `"}]}`
	createBody := `{"kind":"video","size":1048576,"contentType":"video/mp4","fileName":"x.mp4"}`

	cases := []call{
		// create
		{"create: no credentials", "POST", "/v1/uploads", "", createBody, 401},
		{"create: forged grant", "POST", "/v1/uploads", "Bearer " + forgedUpload, createBody, 401},
		{"create: play grant used for upload", "POST", "/v1/uploads", "Bearer " + h.playGrant(mallory, asset), createBody, 401},
		{"create: grant for a different kind", "POST", "/v1/uploads", "Bearer " + h.uploadGrant(mallory, "avatar", 1<<20), createBody, 403},
		{"create: size above grant ceiling", "POST", "/v1/uploads", "Bearer " + h.uploadGrant(mallory, "video", 1000), createBody, 400},
		{"create: size above kind ceiling", "POST", "/v1/uploads", "Bearer " + h.uploadGrant(mallory, "avatar", 1<<40),
			`{"kind":"avatar","size":104857600,"contentType":"image/png","fileName":"x.png"}`, 400},
		{"create: disallowed MIME", "POST", "/v1/uploads", "Bearer " + h.uploadGrant(mallory, "video", 1<<30),
			`{"kind":"video","size":1048576,"contentType":"text/html","fileName":"x.html"}`, 400},
		{"create: unknown field rejected", "POST", "/v1/uploads", "Bearer " + h.uploadGrant(mallory, "video", 1<<30),
			`{"kind":"video","size":1,"contentType":"video/mp4","ownerId":"` + alice + `"}`, 400},
		// cross-user (BOLA/IDOR) on Alice's in-progress upload with Mallory's valid token
		{"status: foreign upload", "GET", "/v1/uploads/" + s2.UploadID, "Upload " + ms.SessionToken, "", 404},
		{"sign: foreign upload", "POST", "/v1/uploads/" + s2.UploadID + "/parts", "Upload " + ms.SessionToken, partBody, 404},
		{"complete: foreign upload", "POST", "/v1/uploads/" + s2.UploadID + "/complete", "Upload " + ms.SessionToken, "", 404},
		{"abort: foreign upload", "DELETE", "/v1/uploads/" + s2.UploadID, "Upload " + ms.SessionToken, "", 404},
		{"status: no token", "GET", "/v1/uploads/" + s2.UploadID, "", "", 404},
		{"status: unknown id", "GET", "/v1/uploads/" + uuid.NewString(), "Upload " + ms.SessionToken, "", 404},
		{"status: malformed id", "GET", "/v1/uploads/..%2f..%2fetc", "Upload " + ms.SessionToken, "", 404},
		// playback
		{"play: no grant", "GET", "/v1/assets/" + asset + "/playback", "", "", 401},
		{"play: forged grant", "GET", "/v1/assets/" + asset + "/playback", "Bearer " + forgedPlay, "", 401},
		{"play: grant for another asset", "GET", "/v1/assets/" + asset + "/playback", "Bearer " + playOther, "", 404},
		{"play: upload grant", "GET", "/v1/assets/" + asset + "/playback", "Bearer " + h.uploadGrant(mallory, "video", 1), "", 401},
		{"hls: no token", "GET", "/v1/hls/" + asset + "/master.m3u8", "", "", 404},
		{"hls: garbage token", "GET", "/v1/hls/" + asset + "/master.m3u8?t=9999999999.AAAA", "", "", 404},
		{"hls: traversal in rendition", "GET", "/v1/hls/" + asset + "/..%2f..%2fsrc/index.m3u8?t=x", "", "", 404},
		{"progress: forged token", "PUT", "/v1/assets/" + asset + "/progress", "Progress 9999999999." + mallory + ".AAAA", `{"positionMs":1}`, 401},
	}
	results := map[string]int{}
	for _, tc := range cases {
		got, body := h.do(tc)
		results[tc.name] = got
		if got != tc.want {
			t.Errorf("%s: got %d want %d (%s)", tc.name, got, tc.want, truncate(body, 160))
		}
	}

	// Alice's playback works and yields tokens bound to her asset only.
	var pb struct {
		HLS           string `json:"hlsUrl"`
		ProgressToken string `json:"progressToken"`
	}
	if code := getJSON(t, h.apiURL+"/v1/assets/"+asset+"/playback", "Bearer "+h.playGrant(alice, asset), &pb); code != 200 {
		t.Fatal(code)
	}
	u, _ := url.Parse(pb.HLS)
	tok := u.Query().Get("t")
	// Replaying Alice's HLS token against another asset id fails.
	if code, _ := h.do(call{method: "GET", path: "/v1/hls/" + otherAsset + "/master.m3u8?t=" + url.QueryEscape(tok)}); code != 404 {
		t.Errorf("hls token replay on other asset: %d", code)
	}
	results["hls: token replay on another asset"] = 404
	if code, _ := h.do(call{method: "PUT", path: "/v1/assets/" + otherAsset + "/progress", auth: "Progress " + pb.ProgressToken, body: `{"positionMs":5}`}); code != 401 {
		t.Errorf("progress token replay on other asset: %d", code)
	}
	results["progress: token replay on another asset"] = 401
	if code, _ := h.do(call{method: "PUT", path: "/v1/assets/" + asset + "/progress", auth: "Progress " + pb.ProgressToken, body: `{"positionMs":4200}`}); code != 204 {
		t.Errorf("own progress: %d", code)
	}

	// Object storage: private bucket, no anonymous access to sources or renditions.
	var srcKey string
	h.db.QueryRow(ctx, `SELECT source_key FROM media.assets WHERE id = $1`, asset).Scan(&srcKey)
	for _, k := range []string{srcKey, "hls/" + asset + "/master.m3u8", "hls/" + asset + "/r240/index.m3u8"} {
		res, err := http.Get(h.s3Pub + "/beginity-media/" + k)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		results["s3 anonymous GET "+strings.SplitN(k, "/", 2)[0]+"/…"] = res.StatusCode
		if res.StatusCode != 403 {
			t.Errorf("anonymous read of %s: %d", k, res.StatusCode)
		}
	}
	res, _ := http.Get(h.s3Pub + "/beginity-media?list-type=2")
	res.Body.Close()
	results["s3 anonymous LIST"] = res.StatusCode
	if res.StatusCode != 403 {
		t.Errorf("anonymous list: %d", res.StatusCode)
	}
	record(t, map[string]any{"cases": results})
}

// Presigned URLs are bound to part number, byte count and SHA-256.
func TestPresignedURLBinding(t *testing.T) {
	h := newHarness(t, "unshaped")
	ctx := context.Background()
	c := h.client(mediaclient.Options{})
	const size = 12 << 20
	s, err := c.Create(ctx, h.uploadGrant(uuid.NewString(), "video", size), "video", "video/mp4", "x.mp4", size)
	if err != nil {
		t.Fatal(err)
	}
	part1 := bytes.Repeat([]byte{1}, 6<<20)
	sum := sha256.Sum256(part1)
	body := fmt.Sprintf(`{"parts":[{"partNumber":1,"size":%d,"sha256":"%s"}]}`, len(part1), base64.StdEncoding.EncodeToString(sum[:]))
	code, raw := h.do(call{method: "POST", path: "/v1/uploads/" + s.UploadID + "/parts", auth: "Upload " + s.SessionToken, body: body})
	if code != 200 {
		t.Fatal(code, raw)
	}
	var env struct {
		Data struct {
			Parts []struct {
				URL     string            `json:"url"`
				Headers map[string]string `json:"headers"`
			} `json:"parts"`
		} `json:"data"`
	}
	json.Unmarshal([]byte(raw), &env)
	p := env.Data.Parts[0]
	put := func(b []byte, headers map[string]string, mutate func(string) string) int {
		u := p.URL
		if mutate != nil {
			u = mutate(u)
		}
		req, _ := http.NewRequest("PUT", u, bytes.NewReader(b))
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	tampered := append([]byte{}, part1...)
	tampered[100] ^= 1
	results := map[string]int{
		"tampered bytes (checksum mismatch)":   put(tampered, p.Headers, nil),
		"checksum header stripped":             put(part1, nil, nil),
		"URL reused for a different part":      put(part1, p.Headers, func(u string) string { return strings.Replace(u, "partNumber=1", "partNumber=2", 1) }),
		"URL reused for a different object":    put(part1, p.Headers, func(u string) string { return strings.Replace(u, s.UploadID[:8], "deadbeef", 1) }),
		"short body (content-length mismatch)": put(part1[:1<<20], p.Headers, nil),
		"correct request":                      put(part1, p.Headers, nil),
	}
	for name, got := range results {
		want := 403
		if name == "correct request" {
			want = 200
		} else if name == "tampered bytes (checksum mismatch)" || name == "short body (content-length mismatch)" {
			want = 400
		}
		if got != want && !(want == 403 && got == 400) && !(want == 400 && got == 403) {
			t.Errorf("%s: got %d", name, got)
		}
		if name != "correct request" && got < 400 {
			t.Errorf("%s accepted", name)
		}
	}
	// Re-declaring part 1 with different content is refused (byte ranges are immutable).
	other := sha256.Sum256([]byte("x"))
	code, _ = h.do(call{method: "POST", path: "/v1/uploads/" + s.UploadID + "/parts", auth: "Upload " + s.SessionToken,
		body: fmt.Sprintf(`{"parts":[{"partNumber":1,"size":%d,"sha256":"%s"}]}`, len(part1), base64.StdEncoding.EncodeToString(other[:]))})
	results["redeclare part with different sha"] = code
	if code != 409 {
		t.Errorf("redeclare: %d", code)
	}
	// Skipping ahead (part 3 before part 2) is refused.
	code, _ = h.do(call{method: "POST", path: "/v1/uploads/" + s.UploadID + "/parts", auth: "Upload " + s.SessionToken,
		body: fmt.Sprintf(`{"parts":[{"partNumber":3,"size":%d,"sha256":"%s"}]}`, 1<<20, base64.StdEncoding.EncodeToString(other[:]))})
	results["declare out of order"] = code
	if code != 400 {
		t.Errorf("out of order: %d", code)
	}
	// Completing with parts missing is refused and names the missing parts.
	code, raw = h.do(call{method: "POST", path: "/v1/uploads/" + s.UploadID + "/complete", auth: "Upload " + s.SessionToken})
	results["complete before all bytes declared"] = code
	if code != 409 {
		t.Errorf("premature complete: %d %s", code, raw)
	}
	record(t, map[string]any{"cases": results})
}

func TestQuotasAndRateLimits(t *testing.T) {
	h := newHarness(t, "unshaped")
	ctx := context.Background()
	user := uuid.NewString()
	c := h.client(mediaclient.Options{})
	// Active-upload cap (configured to 50 in the harness): exceed it.
	var lastErr error
	n := 0
	for i := 0; i < 55; i++ {
		_, err := c.Create(ctx, h.uploadGrant(user, "short", 50<<20), "short", "video/mp4", "q.mp4", 6<<20)
		if err != nil {
			lastErr = err
			break
		}
		n++
	}
	if n != 50 || lastErr == nil || !strings.Contains(lastErr.Error(), "409") {
		t.Fatalf("active upload cap: created %d, err %v", n, lastErr)
	}
	record(t, map[string]any{"activeUploadsAllowed": n, "nextCreate": lastErr.Error()})
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
