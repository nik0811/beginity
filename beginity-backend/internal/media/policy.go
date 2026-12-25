// Package media is the independently deployable media service: resumable
// direct-to-object-storage uploads, asynchronous FFmpeg processing, and signed
// HLS playback. It shares no tables with the core API.
package media

import (
	"strings"
	"time"
)

const (
	MiB = int64(1 << 20)
	GiB = int64(1 << 30)

	// S3 multipart limits: parts 5 MiB..5 GiB (last may be smaller), ≤10,000 parts.
	MinPartSize = 5 * MiB
	MaxPartSize = 64 * MiB // bounded so a lost part on a mobile link costs little
	MaxParts    = 10000
)

// KindPolicy is the server-side ceiling for each media kind. Grants can lower
// these limits but never raise them.
type KindPolicy struct {
	Kind          string
	MaxBytes      int64
	MaxDuration   time.Duration // 0 for images
	DeclaredTypes []string      // accepted client-declared MIME types (advisory only)
	// FFmpeg demuxers accepted after probing the real bytes. Enforced with
	// -format_whitelist, so a file renamed to .mp4 cannot reach other demuxers.
	Formats  string
	Video    bool
	Audio    bool
	Image    bool
	Segment  time.Duration // HLS target segment duration
	MaxPixel int           // image decompression-bomb guard (width*height)
}

var policies = map[string]KindPolicy{
	"image": {Kind: "image", MaxBytes: 20 * MiB, Image: true, MaxPixel: 40_000_000,
		DeclaredTypes: []string{"image/jpeg", "image/png", "image/webp", "image/heic", "image/heif"},
		Formats:       "image2,png_pipe,jpeg_pipe,webp_pipe,mov,mp4,m4a,3gp,3g2,mj2"},
	"avatar": {Kind: "avatar", MaxBytes: 10 * MiB, Image: true, MaxPixel: 40_000_000,
		DeclaredTypes: []string{"image/jpeg", "image/png", "image/webp", "image/heic", "image/heif"},
		Formats:       "image2,png_pipe,jpeg_pipe,webp_pipe,mov,mp4,m4a,3gp,3g2,mj2"},
	"banner": {Kind: "banner", MaxBytes: 15 * MiB, Image: true, MaxPixel: 40_000_000,
		DeclaredTypes: []string{"image/jpeg", "image/png", "image/webp", "image/heic", "image/heif"},
		Formats:       "image2,png_pipe,jpeg_pipe,webp_pipe,mov,mp4,m4a,3gp,3g2,mj2"},
	"short": {Kind: "short", MaxBytes: 1 * GiB, MaxDuration: 3 * time.Minute, Video: true, Segment: 2 * time.Second,
		DeclaredTypes: []string{"video/mp4", "video/quicktime", "video/webm", "video/x-matroska", "video/3gpp"},
		Formats:       "mov,mp4,m4a,3gp,3g2,mj2,matroska,webm"},
	"video": {Kind: "video", MaxBytes: 8 * GiB, MaxDuration: 3 * time.Hour, Video: true, Segment: 4 * time.Second,
		DeclaredTypes: []string{"video/mp4", "video/quicktime", "video/webm", "video/x-matroska", "video/3gpp"},
		Formats:       "mov,mp4,m4a,3gp,3g2,mj2,matroska,webm"},
	"podcast": {Kind: "podcast", MaxBytes: 2 * GiB, MaxDuration: 4 * time.Hour, Audio: true, Segment: 6 * time.Second,
		DeclaredTypes: []string{"audio/mpeg", "audio/mp4", "audio/x-m4a", "audio/aac", "audio/wav", "audio/x-wav", "audio/ogg", "audio/flac", "audio/webm"},
		Formats:       "mp3,mov,mp4,m4a,3gp,3g2,mj2,aac,wav,ogg,flac,matroska,webm"},
}

func PolicyFor(kind string) (KindPolicy, bool) {
	p, ok := policies[kind]
	return p, ok
}

func (p KindPolicy) acceptsDeclaredType(t string) bool {
	t = strings.ToLower(strings.TrimSpace(t))
	for _, allowed := range p.DeclaredTypes {
		if t == allowed {
			return true
		}
	}
	return false
}

// Rendition is one rung of the adaptive bitrate ladder. Heights refer to the
// short edge so vertical shorts and landscape video share one ladder.
type Rendition struct {
	Name         string
	ShortEdge    int
	VideoKbps    int
	MaxRateKbps  int
	AudioKbps    int
	H264Profile  string
	H264Level    string
	CodecsString string
}

// Ladder tuned for 4G: 240p fits a congested ~0.5 Mbps link, 360p/480p cover
// typical 1.5–3 Mbps mobile throughput, and 720p/1080p serve Wi-Fi and good LTE.
var ladder = []Rendition{
	{Name: "r240", ShortEdge: 240, VideoKbps: 300, MaxRateKbps: 400, AudioKbps: 64, H264Profile: "main", H264Level: "3.0", CodecsString: "avc1.4d401e,mp4a.40.2"},
	{Name: "r360", ShortEdge: 360, VideoKbps: 700, MaxRateKbps: 900, AudioKbps: 96, H264Profile: "main", H264Level: "3.0", CodecsString: "avc1.4d401e,mp4a.40.2"},
	{Name: "r480", ShortEdge: 480, VideoKbps: 1200, MaxRateKbps: 1500, AudioKbps: 128, H264Profile: "main", H264Level: "3.1", CodecsString: "avc1.4d401f,mp4a.40.2"},
	{Name: "r720", ShortEdge: 720, VideoKbps: 2500, MaxRateKbps: 3000, AudioKbps: 128, H264Profile: "high", H264Level: "3.1", CodecsString: "avc1.64001f,mp4a.40.2"},
	{Name: "r1080", ShortEdge: 1080, VideoKbps: 5000, MaxRateKbps: 6000, AudioKbps: 128, H264Profile: "high", H264Level: "4.0", CodecsString: "avc1.640028,mp4a.40.2"},
}

// LadderFor returns renditions not exceeding the source's short edge (never
// upscales), always including at least the lowest rung.
func LadderFor(width, height int) []Rendition {
	short := width
	if height < short {
		short = height
	}
	var out []Rendition
	for _, r := range ladder {
		if r.ShortEdge <= short+short/10 { // tolerate e.g. 1072-pixel sources for the 1080 rung
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		out = append(out, ladder[0])
	}
	return out
}
