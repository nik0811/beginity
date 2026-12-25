package media

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Scanner is the malware / content-safety hook. Verdict "allow" publishes,
// "review" holds the asset in pending_review, "block" rejects it.
type Scanner interface {
	Scan(ctx context.Context, path, kind string) (verdict string, err error)
}

type AllowScanner struct{}

func (AllowScanner) Scan(context.Context, string, string) (string, error) { return "allow", nil }

type Processor struct {
	DB    *pgxpool.Pool
	Store ObjectStore
	// Visual looks at pictures and video frames with a vision model (vision.go). Nil turns
	// the check off. VisualFrames caps how many frames of one video are looked at (12 when
	// zero). VisualAllowsOnFailure passes uploads when the model cannot be reached; the
	// default sets them aside for staff.
	Visual                VisualChecker
	VisualFrames          int
	VisualAllowsOnFailure bool
	// VisualWait is how long an upload waits in the queue for a vision model that is not
	// answering (loading, busy, restarting) before it is finished without a verdict and
	// marked "unchecked". Zero: do not wait. An unchecked upload is looked at again later
	// by RecheckUnchecked, so either way the model's answer arrives once it can give one.
	VisualWait time.Duration
	// VisualRetry is how soon a waiting upload is tried again, and how long the model is
	// left alone after it failed to answer. Zero means 20 seconds.
	VisualRetry time.Duration
	visual      visualHealth
	// Audio listens to podcasts and to the soundtrack of shorts and videos (audio.go). Nil
	// turns the check off. It waits, gives up and catches up exactly as Visual does, under
	// the same VisualWait, VisualRetry and VisualAllowsOnFailure.
	Audio    AudioChecker
	audio    visualHealth
	Scanner  Scanner
	Log      *slog.Logger
	Metrics  *Metrics
	TmpDir   string
	FFmpeg   string
	FFprobe  string
	Preset   string // libx264 preset; "veryfast" balances cost and quality
	MaxProbe time.Duration
}

func (p *Processor) Process(ctx context.Context, assetID uuid.UUID) error {
	var kind, sourceKey string
	var sourceSize int64
	var uploaded time.Time
	if err := p.DB.QueryRow(ctx, `SELECT kind, source_key, source_size, created_at FROM media.assets WHERE id = $1 AND status = 'processing'`, assetID).
		Scan(&kind, &sourceKey, &sourceSize, &uploaded); err != nil {
		return permanent("missing_asset", "asset not processable: %v", err)
	}
	policy, ok := PolicyFor(kind)
	if !ok {
		return permanent("unsupported_kind", "kind %q", kind)
	}
	// While a model this upload needs is known to be away, wait here: before the download,
	// so a large video is not fetched again and again just to find the model still silent.
	if !p.modelsAnswering(ctx, policy) {
		if wait := p.visualWaitLeft(uploaded); wait != nil {
			return wait
		}
	}
	work, err := os.MkdirTemp(p.TmpDir, "asset-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	src := filepath.Join(work, "source")

	// 1. Fetch and verify integrity against the per-part SHA-256 declared at upload.
	n, err := p.Store.Download(ctx, sourceKey, src, sourceSize)
	if err != nil {
		return fmt.Errorf("download source: %w", err)
	}
	if n != sourceSize {
		return permanent("integrity", "size %d != declared %d", n, sourceSize)
	}
	if err := p.verifyParts(ctx, assetID, src); err != nil {
		return err
	}

	// 2. Safety scan before any decoder touches the bytes.
	verdict, err := p.Scanner.Scan(ctx, src, kind)
	if err != nil {
		return fmt.Errorf("scan: %w", err)
	}
	if verdict == "block" {
		return permanent("blocked_content", "scanner blocked content")
	}

	// 3. Probe the real bytes (never trust extension or declared MIME).
	pr, err := p.probe(ctx, src, policy)
	if err != nil {
		return err
	}

	// 4. What the picture or video shows. Done before transcoding so nothing is rendered
	// or stored for an upload whose bytes cannot even be sampled.
	visual, err := p.visualCheck(ctx, assetID, src, work, policy, pr, uploaded)
	if err != nil {
		return err
	}
	// 5. What is said in it. Skipped when the picture already settled the matter.
	if visual == nil || visual.Decision != "block" {
		heard, err := p.audioCheck(ctx, assetID, src, work, policy, pr, uploaded)
		if err != nil {
			return err
		}
		visual = strictest(visual, heard)
	}

	out := filepath.Join(work, "out")
	if err := os.MkdirAll(out, 0o700); err != nil {
		return err
	}
	switch {
	case policy.Video:
		err = p.processVideo(ctx, assetID, src, out, policy, pr)
	case policy.Audio:
		err = p.processAudio(ctx, assetID, src, out, policy, pr)
	case policy.Image:
		err = p.processImage(ctx, assetID, src, out, policy, pr)
	}
	if err != nil {
		return err
	}
	status := "ready"
	if verdict == "review" {
		status = "pending_review"
	}
	// The verdict (what was seen and what was heard, whichever is stricter) is recorded in
	// the visual_* columns with the asset and travels to the core API inside the
	// upload receipt. The asset is still "ready": whether it may be published, waits for
	// staff or is refused is the core API's decision, where the staff queue lives.
	var check, category, reason, model *string
	if visual != nil {
		check, category, reason, model = &visual.Decision, &visual.Category, &visual.Reason, &visual.Model
	}
	_, err = p.DB.Exec(ctx, `UPDATE media.assets SET status = $2, ready_at = CASE WHEN $2 = 'ready' THEN now() END,
		visual_check = $3, visual_category = $4, visual_reason = $5, visual_model = $6, updated_at = now() WHERE id = $1`,
		assetID, status, check, category, reason, model)
	return err
}

func (p *Processor) verifyParts(ctx context.Context, assetID uuid.UUID, path string) error {
	rows, err := p.DB.Query(ctx, `SELECT up.byte_offset, up.size, up.sha256 FROM media.upload_parts up
		JOIN media.uploads u ON u.id = up.upload_id WHERE u.asset_id = $1 ORDER BY up.part_number`, assetID)
	if err != nil {
		return err
	}
	defer rows.Close()
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var expectOffset int64
	count := 0
	for rows.Next() {
		var off, size int64
		var want []byte
		if err := rows.Scan(&off, &size, &want); err != nil {
			return err
		}
		if off != expectOffset {
			return permanent("integrity", "part layout gap at %d", off)
		}
		h := sha256.New()
		if _, err := io.Copy(h, io.NewSectionReader(f, off, size)); err != nil {
			return err
		}
		if subtle.ConstantTimeCompare(h.Sum(nil), want) != 1 {
			p.Metrics.Inc("media_integrity_failures_total")
			return permanent("integrity", "checksum mismatch at offset %d", off)
		}
		expectOffset += size
		count++
	}
	if count == 0 {
		return permanent("integrity", "no part checksums recorded")
	}
	return rows.Err()
}

// ---------- probing ----------

type probeResult struct {
	Format struct {
		FormatName string `json:"format_name"`
		Duration   string `json:"duration"`
	} `json:"format"`
	Streams []struct {
		CodecType    string `json:"codec_type"`
		CodecName    string `json:"codec_name"`
		Width        int    `json:"width"`
		Height       int    `json:"height"`
		AvgFrameRate string `json:"avg_frame_rate"`
		Disposition  struct {
			AttachedPic int `json:"attached_pic"`
		} `json:"disposition"`
		SideDataList []struct {
			Rotation float64 `json:"rotation"`
		} `json:"side_data_list"`
		Tags map[string]string `json:"tags"`
	} `json:"streams"`

	duration           time.Duration
	width, height      int // displayed (rotation applied)
	fps                float64
	hasVideo, hasAudio bool
}

// Every FFmpeg/ffprobe invocation: only the local file protocol (no network,
// so a crafted playlist inside an upload cannot cause SSRF) and only the
// demuxers allowed for the kind.
func (p *Processor) baseArgs(policy KindPolicy) []string {
	return []string{"-nostdin", "-hide_banner", "-v", "error", "-protocol_whitelist", "file", "-format_whitelist", policy.Formats}
}

func (p *Processor) probe(ctx context.Context, src string, policy KindPolicy) (*probeResult, error) {
	pctx, cancel := context.WithTimeout(ctx, p.MaxProbe)
	defer cancel()
	args := []string{"-v", "error", "-protocol_whitelist", "file", "-format_whitelist", policy.Formats,
		"-print_format", "json", "-show_format", "-show_streams", "-i", src}
	outb, err := p.run(pctx, p.FFprobe, args, nil)
	if err != nil {
		return nil, permanent("unsupported_format", "probe failed")
	}
	var pr probeResult
	if err := json.Unmarshal(outb, &pr); err != nil {
		return nil, permanent("unsupported_format", "probe output invalid")
	}
	if d, err := strconv.ParseFloat(pr.Format.Duration, 64); err == nil && d > 0 {
		pr.duration = time.Duration(d * float64(time.Second))
	}
	for _, s := range pr.Streams {
		switch s.CodecType {
		case "video":
			if s.Disposition.AttachedPic == 1 || pr.hasVideo {
				continue // cover art in audio files is not a video stream
			}
			pr.hasVideo = true
			pr.width, pr.height = s.Width, s.Height
			rot := 0.0
			for _, sd := range s.SideDataList {
				if sd.Rotation != 0 {
					rot = sd.Rotation
				}
			}
			if r, err := strconv.Atoi(s.Tags["rotate"]); err == nil && rot == 0 {
				rot = float64(r)
			}
			if int(math.Abs(rot))%180 == 90 {
				pr.width, pr.height = pr.height, pr.width
			}
			if num, den, ok := strings.Cut(s.AvgFrameRate, "/"); ok {
				a, _ := strconv.ParseFloat(num, 64)
				b, _ := strconv.ParseFloat(den, 64)
				if b > 0 {
					pr.fps = a / b
				}
			}
		case "audio":
			pr.hasAudio = true
		}
	}
	switch {
	case policy.Video:
		if !pr.hasVideo || pr.width < 16 || pr.height < 16 || pr.width > 8192 || pr.height > 8192 {
			return nil, permanent("unsupported_format", "no usable video stream")
		}
		if pr.duration <= 0 || pr.duration > policy.MaxDuration {
			return nil, permanent("duration", "duration %s outside limit %s", pr.duration, policy.MaxDuration)
		}
	case policy.Audio:
		if !pr.hasAudio {
			return nil, permanent("unsupported_format", "no audio stream")
		}
		if pr.duration <= 0 || pr.duration > policy.MaxDuration {
			return nil, permanent("duration", "duration %s outside limit %s", pr.duration, policy.MaxDuration)
		}
	case policy.Image:
		if !pr.hasVideo || pr.width < 16 || pr.height < 16 || pr.width*pr.height > policy.MaxPixel {
			return nil, permanent("unsupported_format", "image dimensions not allowed")
		}
	}
	return &pr, nil
}

// ---------- video ----------

func (p *Processor) processVideo(ctx context.Context, assetID uuid.UUID, src, out string, policy KindPolicy, pr *probeResult) error {
	rungs := LadderFor(pr.width, pr.height)
	landscape := pr.width >= pr.height
	seg := policy.Segment.Seconds()
	var filt strings.Builder
	fmt.Fprintf(&filt, "[0:v]")
	if pr.fps > 31 {
		filt.WriteString("fps=30,")
	}
	fmt.Fprintf(&filt, "split=%d", len(rungs))
	for i := range rungs {
		fmt.Fprintf(&filt, "[s%d]", i)
	}
	for i, r := range rungs {
		scale := fmt.Sprintf("scale=-2:%d", r.ShortEdge)
		if !landscape {
			scale = fmt.Sprintf("scale=%d:-2", r.ShortEdge)
		}
		fmt.Fprintf(&filt, ";[s%d]%s:flags=bicubic,format=yuv420p[o%d]", i, scale, i)
	}
	args := append(p.baseArgs(policy), "-i", src, "-filter_complex", filt.String())
	var vsm []string
	for i, r := range rungs {
		args = append(args, "-map", fmt.Sprintf("[o%d]", i))
		if pr.hasAudio {
			args = append(args, "-map", "0:a:0")
		}
		si := strconv.Itoa(i)
		args = append(args,
			"-c:v:"+si, "libx264", "-profile:v:"+si, rungs[i].H264Profile, "-level:v:"+si, rungs[i].H264Level,
			"-b:v:"+si, fmt.Sprintf("%dk", r.VideoKbps), "-maxrate:v:"+si, fmt.Sprintf("%dk", r.MaxRateKbps),
			"-bufsize:v:"+si, fmt.Sprintf("%dk", r.MaxRateKbps*2))
		entry := fmt.Sprintf("v:%d", i)
		if pr.hasAudio {
			args = append(args, "-c:a:"+si, "aac", "-b:a:"+si, fmt.Sprintf("%dk", r.AudioKbps))
			entry += fmt.Sprintf(",a:%d", i)
		}
		vsm = append(vsm, entry+",name:"+r.Name)
	}
	args = append(args,
		"-preset", p.Preset, "-pix_fmt", "yuv420p", "-movflags", "+faststart",
		// Identical forced keyframes in every rung keep segment boundaries
		// aligned, so players can switch renditions at any segment.
		"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%g)", seg), "-sc_threshold", "0",
		"-ac", "2", "-ar", "48000",
		"-f", "hls", "-hls_time", fmt.Sprintf("%g", seg), "-hls_playlist_type", "vod",
		"-hls_segment_type", "fmp4", "-hls_flags", "independent_segments", "-hls_fmp4_init_filename", "init.mp4",
		"-hls_segment_filename", filepath.Join(out, "%v", "seg_%05d.m4s"),
		"-master_pl_name", "ffmpeg_master.m3u8", "-var_stream_map", strings.Join(vsm, " "),
		filepath.Join(out, "%v", "index.m3u8"))
	if !pr.hasAudio {
		args = removeFlagPair(removeFlagPair(args, "-ac"), "-ar")
	}
	timeout := 10*time.Minute + 4*pr.duration
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	if _, err := p.run(tctx, p.FFmpeg, args, nil); err != nil {
		if tctx.Err() != nil {
			return fmt.Errorf("transcode timed out after %s", timeout)
		}
		return permanentIfDecode(err)
	}
	p.Metrics.Observe("media_transcode_seconds", time.Since(start).Seconds(), "kind", policy.Kind)
	if pr.duration > 0 {
		p.Metrics.Observe("media_transcode_realtime_ratio", time.Since(start).Seconds()/pr.duration.Seconds(), "kind", policy.Kind)
	}

	// Poster frame (representative frame near 10% of the timeline).
	at := pr.duration / 10
	if at > 5*time.Second {
		at = 5 * time.Second
	}
	poster := filepath.Join(out, "poster.jpg")
	pargs := append(p.baseArgs(policy), "-ss", fmt.Sprintf("%.3f", at.Seconds()), "-i", src, "-frames:v", "1",
		"-vf", "thumbnail=30,scale='if(gte(iw,ih),min(1280,iw),-2)':'if(gte(iw,ih),-2,min(1280,ih))'", "-q:v", "3", "-y", poster)
	if _, err := p.run(ctx, p.FFmpeg, pargs, nil); err != nil {
		p.Log.Warn("poster generation failed", "asset_id", assetID)
		poster = ""
	}

	renditions := make([]renditionRow, 0, len(rungs))
	var master strings.Builder
	master.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-INDEPENDENT-SEGMENTS\n")
	for _, r := range rungs {
		dir := filepath.Join(out, r.Name)
		peak, avg, err := measureBandwidth(filepath.Join(dir, "index.m3u8"), dir)
		if err != nil {
			return err
		}
		w, h := scaledDims(pr.width, pr.height, r.ShortEdge)
		codecs := r.CodecsString
		if !pr.hasAudio {
			codecs = strings.Split(codecs, ",")[0]
		}
		fmt.Fprintf(&master, "#EXT-X-STREAM-INF:BANDWIDTH=%d,AVERAGE-BANDWIDTH=%d,RESOLUTION=%dx%d,CODECS=\"%s\",FRAME-RATE=%.3f\n%s/index.m3u8\n",
			peak, avg, w, h, codecs, math.Min(pr.fps, 30), r.Name)
		renditions = append(renditions, renditionRow{r.Name, w, h, peak, codecs, "hls/" + assetID.String() + "/" + r.Name + "/index.m3u8"})
	}
	if err := os.WriteFile(filepath.Join(out, "master.m3u8"), []byte(master.String()), 0o600); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(out, "ffmpeg_master.m3u8"))
	return p.publish(ctx, assetID, out, pr, renditions, poster, nil)
}

func removeFlagPair(args []string, flag string) []string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return append(args[:i:i], args[i+2:]...)
		}
	}
	return args
}

func scaledDims(w, h, short int) (int, int) {
	if w >= h {
		nw := int(math.Round(float64(w)*float64(short)/float64(h)/2)) * 2
		return nw, short
	}
	nh := int(math.Round(float64(h)*float64(short)/float64(w)/2)) * 2
	return short, nh
}

var extinfRe = regexp.MustCompile(`^#EXTINF:([0-9.]+)`)

// measureBandwidth computes peak and average bits/second from the produced
// segments, so BANDWIDTH in the master playlist reflects the real stream and
// players' ABR decisions are not misled by nominal encoder targets.
func measureBandwidth(playlist, dir string) (peak, avg int, err error) {
	f, err := os.Open(playlist)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	var dur float64
	var totalBits, totalDur float64
	for sc.Scan() {
		line := sc.Text()
		if m := extinfRe.FindStringSubmatch(line); m != nil {
			dur, _ = strconv.ParseFloat(m[1], 64)
			continue
		}
		if strings.HasPrefix(line, "#") || line == "" || dur <= 0 {
			continue
		}
		st, err := os.Stat(filepath.Join(dir, filepath.Base(line)))
		if err != nil {
			return 0, 0, err
		}
		bits := float64(st.Size() * 8)
		if bps := bits / dur; bps > float64(peak) {
			peak = int(bps)
		}
		totalBits += bits
		totalDur += dur
		dur = 0
	}
	if totalDur == 0 {
		return 0, 0, errors.New("empty rendition")
	}
	return peak, int(totalBits / totalDur), sc.Err()
}

type renditionRow struct {
	Name          string
	Width, Height int
	Bandwidth     int
	Codecs        string
	Playlist      string
}

// ---------- audio (podcasts) ----------

var loudnormJSON = regexp.MustCompile(`(?s)\{\s*"input_i".*?\}`)

func (p *Processor) processAudio(ctx context.Context, assetID uuid.UUID, src, out string, policy KindPolicy, pr *probeResult) error {
	timeout := 10*time.Minute + 2*pr.duration
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Pass 1: measure loudness (EBU R128). Podcasts target -16 LUFS, -1.5 dBTP.
	measureArgs := append(p.baseArgs(policy), "-v", "info", "-i", src, "-map", "0:a:0", "-af", "loudnorm=I=-16:TP=-1.5:LRA=11:print_format=json", "-f", "null", "-")
	var stderr bytes.Buffer
	if _, err := p.run(tctx, p.FFmpeg, measureArgs, &stderr); err != nil {
		return permanentIfDecode(err)
	}
	m := loudnormJSON.Find(stderr.Bytes())
	var ln map[string]string
	if m == nil || json.Unmarshal(m, &ln) != nil {
		return errors.New("loudness measurement unavailable")
	}
	norm := fmt.Sprintf("loudnorm=I=-16:TP=-1.5:LRA=11:measured_I=%s:measured_TP=%s:measured_LRA=%s:measured_thresh=%s:offset=%s:linear=true,aresample=48000",
		ln["input_i"], ln["input_tp"], ln["input_lra"], ln["input_thresh"], ln["target_offset"])
	for _, v := range []string{ln["input_i"], ln["input_tp"], ln["input_lra"], ln["input_thresh"], ln["target_offset"]} {
		if _, err := strconv.ParseFloat(v, 64); err != nil {
			return permanent("unsupported_format", "silent or undecodable audio")
		}
	}
	// Pass 2: normalize once, encode two AAC rungs (64k for congested links, 128k).
	args := append(p.baseArgs(policy), "-i", src, "-filter_complex", "[0:a:0]"+norm+",asplit=2[a0][a1]",
		"-map", "[a0]", "-map", "[a1]", "-c:a", "aac", "-b:a:0", "64k", "-b:a:1", "128k", "-ac", "2",
		"-f", "hls", "-hls_time", fmt.Sprintf("%g", policy.Segment.Seconds()), "-hls_playlist_type", "vod",
		"-hls_segment_type", "fmp4", "-hls_flags", "independent_segments", "-hls_fmp4_init_filename", "init.mp4",
		"-hls_segment_filename", filepath.Join(out, "%v", "seg_%05d.m4s"), "-master_pl_name", "ffmpeg_master.m3u8",
		"-var_stream_map", "a:0,name:a64 a:1,name:a128", filepath.Join(out, "%v", "index.m3u8"))
	if _, err := p.run(tctx, p.FFmpeg, args, nil); err != nil {
		return permanentIfDecode(err)
	}
	var master strings.Builder
	master.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-INDEPENDENT-SEGMENTS\n")
	var rows []renditionRow
	for _, name := range []string{"a64", "a128"} {
		dir := filepath.Join(out, name)
		peak, avg, err := measureBandwidth(filepath.Join(dir, "index.m3u8"), dir)
		if err != nil {
			return err
		}
		fmt.Fprintf(&master, "#EXT-X-STREAM-INF:BANDWIDTH=%d,AVERAGE-BANDWIDTH=%d,CODECS=\"mp4a.40.2\"\n%s/index.m3u8\n", peak, avg, name)
		rows = append(rows, renditionRow{name, 0, 0, peak, "mp4a.40.2", "hls/" + assetID.String() + "/" + name + "/index.m3u8"})
	}
	if err := os.WriteFile(filepath.Join(out, "master.m3u8"), []byte(master.String()), 0o600); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(out, "ffmpeg_master.m3u8"))
	pr.width, pr.height = 0, 0
	return p.publish(ctx, assetID, out, pr, rows, "", nil)
}

// ---------- images ----------

func (p *Processor) processImage(ctx context.Context, assetID uuid.UUID, src, out string, policy KindPolicy, pr *probeResult) error {
	type size struct {
		name   string
		long   int
		square bool
	}
	sizes := map[string][]size{
		"avatar": {{"s512", 512, true}, {"s128", 128, true}},
		"banner": {{"w1600", 1600, false}, {"w800", 800, false}},
		"image":  {{"w1600", 1600, false}, {"w800", 800, false}, {"w320", 320, false}},
	}[policy.Kind]
	var variants []imageRow
	for _, sz := range sizes {
		dst := filepath.Join(out, sz.name+".webp")
		vf := fmt.Sprintf("scale='if(gte(iw,ih),min(%d,iw),-2)':'if(gte(iw,ih),-2,min(%d,ih))'", sz.long, sz.long)
		if sz.square {
			vf = fmt.Sprintf("crop='min(iw,ih)':'min(iw,ih)',scale='min(%d,iw)':-2", sz.long)
		}
		// Re-encoding drops EXIF/GPS and any trailing polyglot payload.
		args := append(p.baseArgs(policy), "-i", src, "-frames:v", "1", "-vf", vf+",format=yuva420p",
			"-map_metadata", "-1", "-c:v", "libwebp", "-quality", "82", "-y", dst)
		if _, err := p.run(ctx, p.FFmpeg, args, nil); err != nil {
			return permanentIfDecode(err)
		}
		w, h, err := p.dims(ctx, dst)
		if err != nil {
			return err
		}
		variants = append(variants, imageRow{Name: sz.name, Key: "img/" + assetID.String() + "/" + sz.name + ".webp", Width: w, Height: h})
	}
	pr.duration = 0
	return p.publish(ctx, assetID, out, pr, nil, "", variants)
}

func (p *Processor) dims(ctx context.Context, path string) (int, int, error) {
	outb, err := p.run(ctx, p.FFprobe, []string{"-v", "error", "-protocol_whitelist", "file", "-select_streams", "v:0",
		"-show_entries", "stream=width,height", "-of", "csv=p=0:s=x", path}, nil)
	if err != nil {
		return 0, 0, err
	}
	w, h, _ := strings.Cut(strings.TrimSpace(string(outb)), "x")
	wi, _ := strconv.Atoi(w)
	hi, _ := strconv.Atoi(h)
	return wi, hi, nil
}

// ---------- publish ----------

func (p *Processor) publish(ctx context.Context, assetID uuid.UUID, out string, pr *probeResult, rends []renditionRow, poster string, images []imageRow) error {
	id := assetID.String()
	hlsPrefix := "hls/" + id + "/"
	// Upload segments before playlists so a playlist never references a missing object.
	var files, playlists []string
	err := filepath.WalkDir(out, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if strings.HasSuffix(path, ".m3u8") {
			playlists = append(playlists, path)
		} else {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, f := range append(files, playlists...) {
		rel, _ := filepath.Rel(out, f)
		rel = filepath.ToSlash(rel)
		var key, ctype string
		switch {
		case strings.HasSuffix(rel, ".m3u8"):
			key, ctype = hlsPrefix+rel, "application/vnd.apple.mpegurl"
		case strings.HasSuffix(rel, ".m4s"):
			key, ctype = hlsPrefix+rel, "video/iso.segment"
		case strings.HasSuffix(rel, ".mp4") && strings.Contains(rel, "/"): // fMP4 init segments (init_N.mp4)
			key, ctype = hlsPrefix+rel, "video/mp4"
		case rel == "poster.jpg":
			key, ctype = "img/"+id+"/poster.jpg", "image/jpeg"
		case strings.HasSuffix(rel, ".webp"):
			key, ctype = "img/"+id+"/"+rel, "image/webp"
		default:
			continue
		}
		if err := p.Store.Upload(ctx, key, f, ctype, "public, max-age=31536000, immutable"); err != nil {
			return fmt.Errorf("upload output: %w", err)
		}
	}
	tx, err := p.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var master, posterKey *string
	if len(rends) > 0 {
		m := hlsPrefix + "master.m3u8"
		master = &m
	}
	if poster != "" {
		k := "img/" + id + "/poster.jpg"
		posterKey = &k
	}
	var durMs *int64
	if pr.duration > 0 {
		d := pr.duration.Milliseconds()
		durMs = &d
	}
	var w, h *int
	if pr.width > 0 {
		w, h = &pr.width, &pr.height
	}
	imgJSON, _ := json.Marshal(images)
	if images == nil {
		imgJSON = []byte("[]")
	}
	if _, err := tx.Exec(ctx, `UPDATE media.assets SET duration_ms = $2, width = $3, height = $4, has_audio = $5,
		output_prefix = $6, master_playlist = $7, poster_key = $8, image_variants = $9, updated_at = now() WHERE id = $1`,
		assetID, durMs, w, h, pr.hasAudio, hlsPrefix, master, posterKey, imgJSON); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM media.renditions WHERE asset_id = $1`, assetID); err != nil {
		return err
	}
	for _, r := range rends {
		var rw, rh *int
		if r.Width > 0 {
			rw, rh = &r.Width, &r.Height
		}
		if _, err := tx.Exec(ctx, `INSERT INTO media.renditions (asset_id, name, width, height, bandwidth, codecs, playlist) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
			assetID, r.Name, rw, rh, r.Bandwidth, r.Codecs, r.Playlist); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// ---------- process execution ----------

type execError struct {
	err    error
	stderr string
}

func (e *execError) Error() string { return e.err.Error() + ": " + e.stderr }

func (p *Processor) run(ctx context.Context, bin string, args []string, stderr *bytes.Buffer) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.Env = []string{"PATH=/usr/bin:/bin"} // no proxy or credential env reaches FFmpeg
	var stdout, errb bytes.Buffer
	cmd.Stdout = &stdout
	if stderr != nil {
		cmd.Stderr = stderr
	} else {
		cmd.Stderr = &errb
	}
	if err := cmd.Run(); err != nil {
		msg := errb.String()
		if stderr != nil {
			msg = stderr.String()
		}
		return nil, &execError{err: err, stderr: truncate(msg, 400)}
	}
	return stdout.Bytes(), nil
}

func permanentIfDecode(err error) error {
	var ee *execError
	if errors.As(err, &ee) {
		s := strings.ToLower(ee.stderr)
		if strings.Contains(s, "invalid data") || strings.Contains(s, "not allowed") || strings.Contains(s, "could not find codec") ||
			strings.Contains(s, "moov atom not found") || strings.Contains(s, "no such filter") || strings.Contains(s, "does not contain any stream") {
			return permanent("unsupported_format", "decoder rejected input")
		}
	}
	return err
}
