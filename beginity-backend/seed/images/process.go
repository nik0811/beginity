// Process seed source photos into the same WebP variants the media worker writes.
//
//	go run ./seed/images/process.go
//
// Reads JPEGs from seed/images/src/{avatars,banners,posts,logos,covers}/
// Writes seed/images/<uuid>/<variant>.webp and seed/images/manifest.json.
//
// S3 object keys used at live-load time (not uploaded by this helper):
//
//	img/<id>/<variant>.webp
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/google/uuid"
)

const formatWhitelist = "image2,png_pipe,jpeg_pipe,webp_pipe,mov,mp4,m4a,3gp,3g2,mj2"

type size struct {
	name   string
	long   int
	square bool
}

type item struct {
	ID     string            `json:"id"`
	Kind   string            `json:"kind"`
	Region string            `json:"region,omitempty"`
	Gender string            `json:"gender,omitempty"`
	Source string            `json:"source,omitempty"`
	Files  map[string]string `json:"files"`
}

type manifest struct {
	S3KeyPattern string `json:"s3_key_pattern"`
	Avatars      []item `json:"avatars"`
	Banners      []item `json:"banners"`
	Posts        []item `json:"posts"`
	Logos        []item `json:"logos"`
	Covers       []item `json:"covers"`
}

type job struct {
	src     string
	kind    string
	bucket  string
	sizes   []size
}

func main() {
	root, err := os.Getwd()
	if err != nil {
		fatal(err)
	}
	// Allow running from repo root or from seed/images.
	imgRoot := filepath.Join(root, "seed", "images")
	if _, err := os.Stat(filepath.Join(root, "src")); err == nil {
		imgRoot = root
	} else if _, err := os.Stat(imgRoot); err != nil {
		fatal(fmt.Errorf("run from beginity-backend or seed/images: %w", err))
	}

	ffmpeg := look("FFMPEG", "ffmpeg")
	if full := "/opt/homebrew/opt/ffmpeg-full/bin/ffmpeg"; fileExists(full) {
		if ffmpeg == "ffmpeg" || !hasLibwebp(ffmpeg) {
			ffmpeg = full
		}
	}
	if !hasLibwebp(ffmpeg) {
		fatal(fmt.Errorf("ffmpeg at %s has no libwebp encoder; install ffmpeg-full or set FFMPEG", ffmpeg))
	}

	jobs := []job{
		{src: filepath.Join(imgRoot, "src", "avatars"), kind: "avatar", bucket: "avatars", sizes: []size{{"s512", 512, true}, {"s128", 128, true}}},
		{src: filepath.Join(imgRoot, "src", "banners"), kind: "banner", bucket: "banners", sizes: []size{{"w1600", 1600, false}, {"w800", 800, false}}},
		{src: filepath.Join(imgRoot, "src", "posts"), kind: "image", bucket: "posts", sizes: []size{{"w1600", 1600, false}, {"w800", 800, false}, {"w320", 320, false}}},
		{src: filepath.Join(imgRoot, "src", "logos"), kind: "image", bucket: "logos", sizes: []size{{"s512", 512, true}, {"s128", 128, true}, {"w1600", 1600, false}, {"w800", 800, false}, {"w320", 320, false}}},
		{src: filepath.Join(imgRoot, "src", "covers"), kind: "image", bucket: "covers", sizes: []size{{"w1600", 1600, false}, {"w800", 800, false}, {"w320", 320, false}}},
	}

	out := manifest{S3KeyPattern: "img/<id>/<variant>.webp"}
	workers := runtime.NumCPU()
	if workers < 2 {
		workers = 2
	}
	reuse := existingIDs(filepath.Join(imgRoot, "manifest.json"))

	for _, j := range jobs {
		items, err := processBucket(ffmpeg, imgRoot, j, workers, reuse)
		if err != nil {
			fatal(err)
		}
		switch j.bucket {
		case "avatars":
			out.Avatars = items
		case "banners":
			out.Banners = items
		case "posts":
			out.Posts = items
		case "logos":
			out.Logos = items
		case "covers":
			out.Covers = items
		}
		fmt.Fprintf(os.Stderr, "%s: %d\n", j.bucket, len(items))
	}

	path := filepath.Join(imgRoot, "manifest.json")
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		fatal(err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		fatal(err)
	}
	fmt.Fprintf(os.Stderr, "wrote %s\n", path)
}

func processBucket(ffmpeg, imgRoot string, j job, workers int, reuse map[string]string) ([]item, error) {
	entries, err := os.ReadDir(j.src)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		ext := strings.ToLower(filepath.Ext(name))
		if ext == ".jpg" || ext == ".jpeg" || ext == ".png" || ext == ".webp" {
			files = append(files, filepath.Join(j.src, name))
		}
	}
	sort.Strings(files)
	if len(files) == 0 {
		return nil, fmt.Errorf("no source images in %s", j.src)
	}

	items := make([]item, len(files))
	errCh := make(chan error, len(files))
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i, src := range files {
		wg.Add(1)
		go func(i int, src string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			base := filepath.Base(src)
			id := reuse[j.bucket+"/"+base]
			if id == "" {
				id = uuid.NewString()
			}
			dir := filepath.Join(imgRoot, id)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				errCh <- err
				return
			}
			filesMap := make(map[string]string, len(j.sizes))
			for _, sz := range j.sizes {
				dst := filepath.Join(dir, sz.name+".webp")
				if err := encode(ffmpeg, src, dst, sz); err != nil {
					errCh <- fmt.Errorf("%s %s: %w", src, sz.name, err)
					return
				}
				filesMap[sz.name] = id + "/" + sz.name + ".webp"
			}
			region, gender := portraitLabels(base)
			items[i] = item{ID: id, Kind: j.kind, Region: region, Gender: gender, Source: base, Files: filesMap}
		}(i, src)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			return nil, err
		}
	}
	return items, nil
}

func encode(ffmpeg, src, dst string, sz size) error {
	vf := fmt.Sprintf("scale='if(gte(iw,ih),min(%d,iw),-2)':'if(gte(iw,ih),-2,min(%d,ih))'", sz.long, sz.long)
	if sz.square {
		vf = fmt.Sprintf("crop='min(iw,ih)':'min(iw,ih)',scale='min(%d,iw)':-2", sz.long)
	}
	args := []string{
		"-nostdin", "-hide_banner", "-v", "error",
		"-protocol_whitelist", "file",
		"-format_whitelist", formatWhitelist,
		"-i", src,
		"-frames:v", "1",
		"-vf", vf + ",format=yuva420p",
		"-map_metadata", "-1",
		"-c:v", "libwebp",
		"-quality", "82",
		"-y", dst,
	}
	cmd := exec.Command(ffmpeg, args...)
	cmd.Env = []string{"PATH=/usr/bin:/bin:/opt/homebrew/bin:/opt/homebrew/opt/ffmpeg-full/bin"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func portraitLabels(name string) (region, gender string) {
	// portrait-in-m-01.jpg
	parts := strings.Split(strings.TrimSuffix(name, filepath.Ext(name)), "-")
	if len(parts) >= 4 && parts[0] == "portrait" {
		return parts[1], parts[2]
	}
	return "", ""
}

func existingIDs(path string) map[string]string {
	out := map[string]string{}
	raw, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return out
	}
	add := func(bucket string, items []item) {
		for i, it := range items {
			src := it.Source
			if src == "" {
				continue
			}
			out[bucket+"/"+src] = it.ID
			_ = i
		}
	}
	add("avatars", m.Avatars)
	add("banners", m.Banners)
	add("posts", m.Posts)
	add("logos", m.Logos)
	add("covers", m.Covers)
	return out
}

func look(env, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(env)); v != "" {
		return v
	}
	if p, err := exec.LookPath(fallback); err == nil {
		return p
	}
	return fallback
}

func hasLibwebp(ffmpeg string) bool {
	cmd := exec.Command(ffmpeg, "-hide_banner", "-encoders")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), "libwebp")
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
