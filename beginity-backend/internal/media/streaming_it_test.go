package media_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/beginity/backend/internal/netsim"
	"github.com/google/uuid"
)

type variant struct {
	bandwidth int
	res       string
	codecs    string
	url       string
	init      string
	segs      []string
	durs      []float64
}

var (
	streamInfRe = regexp.MustCompile(`BANDWIDTH=(\d+)`)
	resRe       = regexp.MustCompile(`RESOLUTION=(\d+x\d+)`)
	codecsRe    = regexp.MustCompile(`CODECS="([^"]+)"`)
	mapRe       = regexp.MustCompile(`#EXT-X-MAP:URI="([^"]+)"`)
	extinfRe    = regexp.MustCompile(`#EXTINF:([0-9.]+)`)
)

func get(c *http.Client, u string) ([]byte, time.Duration, error) {
	t0 := time.Now()
	res, err := c.Get(u)
	if err != nil {
		return nil, 0, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if res.StatusCode != 200 {
		return nil, 0, fmt.Errorf("status %d", res.StatusCode)
	}
	return b, time.Since(t0), err
}

func loadVariants(t *testing.T, c *http.Client, master string) []variant {
	body, _, err := get(c, master)
	if err != nil {
		t.Fatal(err)
	}
	var vs []variant
	lines := strings.Split(string(body), "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "#EXT-X-STREAM-INF") && i+1 < len(lines) {
			bw, _ := strconv.Atoi(streamInfRe.FindStringSubmatch(l)[1])
			v := variant{bandwidth: bw, url: lines[i+1]}
			if m := resRe.FindStringSubmatch(l); m != nil {
				v.res = m[1]
			}
			if m := codecsRe.FindStringSubmatch(l); m != nil {
				v.codecs = m[1]
			}
			vs = append(vs, v)
		}
	}
	for i := range vs {
		pl, _, err := get(c, vs[i].url)
		if err != nil {
			t.Fatal(err)
		}
		s := string(pl)
		if m := mapRe.FindStringSubmatch(s); m != nil {
			vs[i].init = m[1]
		}
		var d float64
		for _, l := range strings.Split(s, "\n") {
			if m := extinfRe.FindStringSubmatch(l); m != nil {
				d, _ = strconv.ParseFloat(m[1], 64)
			} else if strings.HasPrefix(l, "http") {
				vs[i].segs = append(vs[i].segs, l)
				vs[i].durs = append(vs[i].durs, d)
			}
		}
	}
	sort.Slice(vs, func(a, b int) bool { return vs[a].bandwidth < vs[b].bandwidth })
	return vs
}

// Structural checks a player relies on: ladder, CODECS, aligned segments, keyframes.
func TestHLSLadderAndSegmentAlignment(t *testing.T) {
	h := newHarness(t, "unshaped")
	h.startWorker()
	cases := []struct {
		name, kind string
		w, h       int
		target     float64
		rungs      int
	}{
		{"landscape-1080p-video", "video", 1920, 1080, 4, 5},
		{"vertical-1080x1920-short", "short", 1080, 1920, 2, 5},
	}
	out := map[string]any{}
	for _, tc := range cases {
		src := videoFixture(t, tc.name+".mp4", tc.w, tc.h, 16, 8000)
		user := uuid.NewString()
		start := time.Now()
		asset := h.uploadFile(user, tc.kind, "video/mp4", src)
		if status, fc := h.waitAsset(asset, 5*time.Minute); status != "ready" {
			t.Fatalf("%s: %s %s", tc.name, status, fc)
		}
		procSecs := time.Since(start).Seconds()
		var pb struct {
			HLS string `json:"hlsUrl"`
		}
		getJSON(t, h.apiURL+"/v1/assets/"+asset+"/playback", "Bearer "+h.playGrant(user, asset), &pb)
		vs := loadVariants(t, http.DefaultClient, pb.HLS)
		if len(vs) != tc.rungs {
			t.Fatalf("%s: %d rungs", tc.name, len(vs))
		}
		ladder := []string{}
		for i, v := range vs {
			if v.res == "" || v.codecs == "" || !strings.HasPrefix(v.codecs, "avc1.") {
				t.Fatalf("%s: variant missing RESOLUTION/CODECS: %+v", tc.name, v)
			}
			if len(v.segs) != len(vs[0].segs) {
				t.Fatalf("%s: segment counts differ between rungs (not switchable)", tc.name)
			}
			for j, d := range v.durs[:len(v.durs)-1] {
				if math.Abs(d-tc.target) > 0.05 {
					t.Fatalf("%s: rung %d segment %d duration %.3f (target %.0f)", tc.name, i, j, d, tc.target)
				}
			}
			ladder = append(ladder, fmt.Sprintf("%s@%dk", v.res, v.bandwidth/1000))
		}
		// Every segment of the lowest and highest rung must begin with a keyframe.
		for _, v := range []variant{vs[0], vs[len(vs)-1]} {
			initB, _, _ := get(http.DefaultClient, v.init)
			for j, s := range v.segs {
				segB, _, _ := get(http.DefaultClient, s)
				if !startsWithKeyframe(t, append(append([]byte{}, initB...), segB...)) {
					t.Fatalf("%s: %s segment %d does not start with a keyframe", tc.name, v.res, j)
				}
			}
		}
		// Range requests work against delivered objects (players use them for byte-range fetches).
		req, _ := http.NewRequest("GET", vs[0].segs[0], nil)
		req.Header.Set("Range", "bytes=0-1023")
		res, err := http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != 206 {
			t.Fatalf("range request: %v %v", err, res.StatusCode)
		}
		res.Body.Close()
		out[tc.name] = map[string]any{"ladder": ladder, "segmentTarget": tc.target, "segmentsPerRung": len(vs[0].segs), "uploadPlusProcessingSeconds": procSecs, "rangeRequest": 206}
	}
	record(t, out)
}

func startsWithKeyframe(t *testing.T, b []byte) bool {
	f := filepath.Join(t.TempDir(), "s.mp4")
	os.WriteFile(f, b, 0o600)
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "frame=key_frame", "-read_intervals", "%+#1", "-of", "csv=p=0", f).Output()
	return err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "1")
}

// An ABR player model following hls.js defaults: dual EWMA throughput
// estimate (fast/slow, take the minimum), BANDWIDTH factor 0.95 to stay and
// 0.7 to switch up, and the fragment-abandon rule (drop to the lowest
// rendition when the current download would outlast the buffer). Run in real
// time over the emulated link.
type session struct {
	StartupMs    int64    `json:"startupMs"`
	Rebuffers    int      `json:"rebuffers"`
	RebufferMs   int64    `json:"rebufferMs"`
	Abandons     int      `json:"abandonedFragments"`
	Choices      []string `json:"renditionPerSegment"`
	AvgKbps      int      `json:"avgSelectedKbps"`
	EstimateKbps []int    `json:"throughputEstimateKbps"`
}

func getWithTimeout(c *http.Client, u string, timeout time.Duration) ([]byte, time.Duration, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
	t0 := time.Now()
	res, err := c.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err == nil && res.StatusCode != 200 {
		err = fmt.Errorf("status %d", res.StatusCode)
	}
	return b, time.Since(t0), err
}

func play(t *testing.T, master string, onSegment func(i int)) session {
	c := &http.Client{Timeout: 60 * time.Second}
	t0 := time.Now()
	vs := loadVariantsNoFatal(c, master)
	if len(vs) == 0 {
		t.Fatal("no variants")
	}
	inits := map[int][]byte{}
	fast, slow := 500_000.0, 500_000.0 // hls.js default initial estimate (bits/s)
	cur := 0
	choose := func() int {
		est := math.Min(fast, slow)
		best := 0
		for i, v := range vs {
			f := 0.95
			if i > cur {
				f = 0.7
			}
			if float64(v.bandwidth) <= f*est {
				best = i
			}
		}
		return best
	}
	var s session
	var buffer float64
	var playing bool
	last := time.Now()
	totalBw := 0
	drain := func() {
		now := time.Now()
		if playing {
			buffer -= now.Sub(last).Seconds()
			if buffer < 0 {
				s.Rebuffers++
				s.RebufferMs += int64(-buffer * 1000)
				buffer = 0
			}
		}
		last = now
	}
	for i := range vs[0].segs {
		if onSegment != nil {
			onSegment(i)
		}
		r := choose()
		var b []byte
		var el time.Duration
		var err error
		for attempt := 0; attempt < 6; attempt++ {
			if _, ok := inits[r]; !ok {
				ib, _, ierr := getWithTimeout(c, vs[r].init, 30*time.Second)
				if ierr != nil {
					err = ierr
					continue
				}
				inits[r] = ib
			}
			// Abandon rule: a fragment that would outlast the buffer is dropped
			// in favour of the lowest rendition (never abandon the lowest).
			timeout := 30 * time.Second
			if playing && r > 0 {
				timeout = time.Duration(math.Max(buffer-0.5, 1.0) * float64(time.Second))
			}
			b, el, err = getWithTimeout(c, vs[r].segs[i], timeout)
			if err == nil {
				break
			}
			if r > 0 {
				s.Abandons++
				slow, fast = math.Min(slow, fast)/2, math.Min(slow, fast)/2
				r = 0
				continue
			}
			time.Sleep(300 * time.Millisecond)
		}
		if err != nil {
			t.Fatal(err)
		}
		cur = r
		bps := float64(len(b)*8) / math.Max(el.Seconds(), 0.001)
		fast = 0.5*fast + 0.5*bps
		slow = 0.85*slow + 0.15*bps
		s.EstimateKbps = append(s.EstimateKbps, int(math.Min(fast, slow)/1000))
		drain()
		buffer += vs[r].durs[i]
		if !playing {
			playing = true
			s.StartupMs = time.Since(t0).Milliseconds()
		}
		s.Choices = append(s.Choices, vs[r].res)
		totalBw += vs[r].bandwidth
		if buffer > 12 { // forward buffer cap
			wait := time.Duration((buffer - 12) * float64(time.Second))
			time.Sleep(wait)
			drain()
		}
	}
	s.AvgKbps = totalBw / len(vs[0].segs) / 1000
	return s
}

func loadVariantsNoFatal(c *http.Client, master string) []variant {
	tt := &testing.T{}
	defer func() { recover() }()
	return loadVariants(tt, c, master)
}

func TestAdaptiveStreamingOver4G(t *testing.T) {
	h := newHarness(t, "unshaped")
	h.startWorker()
	src := videoFixture(t, "abr-1080p.mp4", 1920, 1080, 40, 8000)
	user := uuid.NewString()
	asset := h.uploadFile(user, "video", "video/mp4", src)
	if status, fc := h.waitAsset(asset, 5*time.Minute); status != "ready" {
		t.Fatalf("%s %s", status, fc)
	}
	results := map[string]session{}
	for _, prof := range []string{"4g-good", "4g-typ", "4g-poor"} {
		h.link.SetProfile(netsim.Profiles[prof])
		var pb struct {
			HLS string `json:"hlsUrl"`
		}
		getJSON(t, h.apiURL+"/v1/assets/"+asset+"/playback", "Bearer "+h.playGrant(user, asset), &pb)
		s := play(t, pb.HLS, nil)
		results[prof] = s
		t.Logf("%-8s startup=%dms rebuffers=%d (%dms) avg=%dkbps choices=%v", prof, s.StartupMs, s.Rebuffers, s.RebufferMs, s.AvgKbps, s.Choices)
	}
	// Mid-stream degradation: good LTE → congested cell after 3 segments.
	h.link.SetProfile(netsim.Profiles["4g-good"])
	var pb struct {
		HLS string `json:"hlsUrl"`
	}
	getJSON(t, h.apiURL+"/v1/assets/"+asset+"/playback", "Bearer "+h.playGrant(user, asset), &pb)
	drop := play(t, pb.HLS, func(i int) {
		if i == 3 {
			h.link.SetProfile(netsim.Profiles["4g-poor"])
		}
	})
	results["good→poor at segment 3"] = drop
	t.Logf("drop     startup=%dms rebuffers=%d (%dms) abandons=%d choices=%v", drop.StartupMs, drop.Rebuffers, drop.RebufferMs, drop.Abandons, drop.Choices)

	if results["4g-typ"].StartupMs > 3000 {
		t.Errorf("startup on typical 4G %dms > 3000ms", results["4g-typ"].StartupMs)
	}
	if !(results["4g-good"].AvgKbps > results["4g-typ"].AvgKbps && results["4g-typ"].AvgKbps > results["4g-poor"].AvgKbps) {
		t.Errorf("quality did not track bandwidth: %+v", results)
	}
	if hi := results["4g-good"].Choices[len(results["4g-good"].Choices)-1]; !(strings.HasSuffix(hi, "x1080") || strings.HasSuffix(hi, "x720")) {
		t.Errorf("good 4G never reached HD: %v", results["4g-good"].Choices)
	}
	for _, c := range results["4g-poor"].Choices[2:] {
		if !(strings.HasSuffix(c, "x240") || strings.HasSuffix(c, "x360")) {
			t.Errorf("poor 4G selected %s", c)
		}
	}
	// After the drop the player must step down within 3 segments.
	stepped := false
	for _, c := range drop.Choices[4:min(len(drop.Choices), 7)] {
		if strings.HasSuffix(c, "x240") || strings.HasSuffix(c, "x360") || strings.HasSuffix(c, "x480") {
			stepped = true
		}
	}
	if !stepped {
		t.Errorf("did not adapt down after drop: %v", drop.Choices)
	}
	if results["4g-poor"].Rebuffers > 1 || results["4g-typ"].Rebuffers > 0 || drop.RebufferMs > 5000 {
		t.Errorf("too many rebuffers: %+v", results)
	}
	record(t, map[string]any{"sessions": results})
	_ = bytes.MinRead
}
