// Command seedmedia uploads the processed seed image pool to live SeaweedFS
// and inserts ready media.assets rows. It does not write media_items; the
// seed loader inserts those. Founder media IDs are never overwritten.
//
//	go run ./cmd/seedmedia --live
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/beginity/backend/internal/media"
	"github.com/beginity/backend/internal/seed"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

var founderMedia = map[string]bool{
	"298eed20-a761-427a-aa97-a4e694c90844": true,
	"1b74a2dc-c6b4-4150-ad1c-20b0703e1a8e": true,
}

type imageRow struct {
	Name   string `json:"name"`
	Key    string `json:"key"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

type poolItem struct {
	ID    string
	Kind  string
	Files map[string]string
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(logger); err != nil {
		logger.Error("seed media upload failed", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	live := flag.Bool("live", false, "port-forward founderverse and read cluster secrets")
	kubeContext := flag.String("context", seed.LiveContext, "kubectl context")
	namespace := flag.String("namespace", seed.LiveNamespace, "kubectl namespace")
	flag.Parse()

	root, err := backendRoot()
	if err != nil {
		return err
	}
	imgRoot := filepath.Join(root, "seed", "images")
	items, err := loadPool(filepath.Join(imgRoot, "manifest.json"))
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	creds, cleanup, err := seed.LoadCreds(ctx, *live, *kubeContext, *namespace)
	if err != nil {
		return err
	}
	defer cleanup()
	if creds.MediaDatabaseURL == "" {
		return fmt.Errorf("media database URL missing")
	}
	if creds.S3Endpoint == "" || creds.S3Bucket == "" || creds.S3AccessKey == "" || creds.S3SecretKey == "" {
		return fmt.Errorf("object storage settings missing")
	}

	store, err := media.NewS3Store(media.S3Config{
		Endpoint:  creds.S3Endpoint,
		Region:    "us-east-1",
		AccessKey: creds.S3AccessKey,
		SecretKey: creds.S3SecretKey,
		Bucket:    creds.S3Bucket,
		PathStyle: true,
	})
	if err != nil {
		return fmt.Errorf("open object store")
	}

	core, err := pgxpool.New(ctx, creds.DatabaseURL)
	if err != nil {
		return fmt.Errorf("connect database")
	}
	defer core.Close()
	mediaDB, err := pgxpool.New(ctx, creds.MediaDatabaseURL)
	if err != nil {
		return fmt.Errorf("connect media database")
	}
	defer mediaDB.Close()

	var owner uuid.UUID
	if err := core.QueryRow(ctx, `
		SELECT u.id FROM users u JOIN profiles p ON p.user_id = u.id
		WHERE lower(p.username) = $1 AND u.deleted_at IS NULL`, seed.FounderUsername).Scan(&owner); err != nil {
		return fmt.Errorf("founder owner not found")
	}

	uploaded, skipped, assets := 0, 0, 0
	for i, it := range items {
		if founderMedia[it.ID] {
			return fmt.Errorf("pool id collides with founder media")
		}
		id, err := uuid.Parse(it.ID)
		if err != nil {
			return err
		}
		var variants []imageRow
		var sourceKey string
		var sourceSize int64
		var width, height int
		for _, name := range variantOrder(it.Files) {
			rel := it.Files[name]
			path := filepath.Join(imgRoot, rel)
			st, err := os.Stat(path)
			if err != nil {
				return fmt.Errorf("missing variant %s/%s", it.ID, name)
			}
			w, h, err := webpDims(path)
			if err != nil {
				return fmt.Errorf("dims %s/%s: %w", it.ID, name, err)
			}
			key := "img/" + it.ID + "/" + name + ".webp"
			if err := store.Upload(ctx, key, path, "image/webp", "public, max-age=31536000, immutable"); err != nil {
				return fmt.Errorf("upload %s: %w", key, err)
			}
			uploaded++
			variants = append(variants, imageRow{Name: name, Key: key, Width: w, Height: h})
			if sourceKey == "" {
				sourceKey, sourceSize, width, height = key, st.Size(), w, h
			}
		}
		raw, err := json.Marshal(variants)
		if err != nil {
			return err
		}
		tag, err := mediaDB.Exec(ctx, `
			INSERT INTO media.assets (
			  id, owner_id, kind, status, source_key, source_size, width, height,
			  output_prefix, image_variants, visual_check, ready_at, created_at, updated_at
			) VALUES (
			  $1,$2,$3,'ready',$4,$5,$6,$7,$8,$9,'allow', now(), now(), now()
			)
			ON CONFLICT (id) DO UPDATE SET
			  kind = EXCLUDED.kind,
			  status = 'ready',
			  source_key = EXCLUDED.source_key,
			  source_size = EXCLUDED.source_size,
			  width = EXCLUDED.width,
			  height = EXCLUDED.height,
			  output_prefix = EXCLUDED.output_prefix,
			  image_variants = EXCLUDED.image_variants,
			  visual_check = 'allow',
			  ready_at = COALESCE(media.assets.ready_at, now()),
			  updated_at = now()
			WHERE media.assets.id <> ALL($10::uuid[])`,
			id, owner, it.Kind, sourceKey, sourceSize, width, height,
			"img/"+it.ID+"/", raw,
			[]uuid.UUID{
				uuid.MustParse("298eed20-a761-427a-aa97-a4e694c90844"),
				uuid.MustParse("1b74a2dc-c6b4-4150-ad1c-20b0703e1a8e"),
			})
		if err != nil {
			return fmt.Errorf("insert media.assets %s: %w", it.ID, err)
		}
		if tag.RowsAffected() == 0 {
			skipped++
		} else {
			assets++
		}
		if (i+1)%40 == 0 || i+1 == len(items) {
			logger.Info("uploaded pool", "assets", i+1, "of", len(items), "objects", uploaded)
		}
	}
	logger.Info("seed media upload complete", "pool", len(items), "objects", uploaded, "assets_written", assets, "skipped", skipped)
	return nil
}

func loadPool(path string) ([]poolItem, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var extra struct {
		Avatars []struct {
			ID    string            `json:"id"`
			Kind  string            `json:"kind"`
			Files map[string]string `json:"files"`
		} `json:"avatars"`
		Banners []struct {
			ID    string            `json:"id"`
			Kind  string            `json:"kind"`
			Files map[string]string `json:"files"`
		} `json:"banners"`
		Posts []struct {
			ID    string            `json:"id"`
			Kind  string            `json:"kind"`
			Files map[string]string `json:"files"`
		} `json:"posts"`
		Logos []struct {
			ID    string            `json:"id"`
			Kind  string            `json:"kind"`
			Files map[string]string `json:"files"`
		} `json:"logos"`
		Covers []struct {
			ID    string            `json:"id"`
			Kind  string            `json:"kind"`
			Files map[string]string `json:"files"`
		} `json:"covers"`
	}
	if err := json.Unmarshal(raw, &extra); err != nil {
		return nil, err
	}
	var out []poolItem
	add := func(id, kind string, files map[string]string) {
		out = append(out, poolItem{ID: id, Kind: kind, Files: files})
	}
	for _, it := range extra.Avatars {
		add(it.ID, "avatar", it.Files)
	}
	for _, it := range extra.Banners {
		add(it.ID, "banner", it.Files)
	}
	for _, it := range extra.Posts {
		add(it.ID, "image", it.Files)
	}
	for _, it := range extra.Logos {
		add(it.ID, "image", it.Files)
	}
	for _, it := range extra.Covers {
		add(it.ID, "image", it.Files)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("empty image pool")
	}
	return out, nil
}

func variantOrder(files map[string]string) []string {
	order := []string{"s512", "s128", "w1600", "w800", "w320"}
	var out []string
	for _, name := range order {
		if _, ok := files[name]; ok {
			out = append(out, name)
		}
	}
	return out
}

func webpDims(path string) (int, int, error) {
	cmd := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=width,height", "-of", "csv=p=0:s=x", path)
	out, err := cmd.Output()
	if err != nil {
		return 0, 0, err
	}
	w, h, ok := strings.Cut(strings.TrimSpace(string(out)), "x")
	if !ok {
		return 0, 0, fmt.Errorf("ffprobe output %q", strings.TrimSpace(string(out)))
	}
	wi, err := strconv.Atoi(w)
	if err != nil {
		return 0, 0, err
	}
	hi, err := strconv.Atoi(h)
	if err != nil {
		return 0, 0, err
	}
	return wi, hi, nil
}

func backendRoot() (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	candidates := []string{wd, filepath.Join(wd, "beginity-backend")}
	for _, c := range candidates {
		if _, err := os.Stat(filepath.Join(c, "go.mod")); err == nil {
			return c, nil
		}
	}
	return "", fmt.Errorf("run from the beginity-backend directory")
}
