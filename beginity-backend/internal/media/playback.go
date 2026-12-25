package media

import (
	"bufio"
	"container/list"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/beginity/backend/internal/grant"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Playback tokens: "<exp>.<b64url(HMAC-SHA256(key, "hls:v1:"+assetID+":"+exp))>".
// The same key and algorithm are verifiable at a CDN edge (see deploy/cdn), so
// segments can be cached under their path while access stays authorized.
func (s *Service) hlsToken(assetID string, exp time.Time) string {
	e := strconv.FormatInt(exp.Unix(), 10)
	mac := hmac.New(sha256.New, s.cfg.PlaybackKey)
	mac.Write([]byte("hls:v1:" + assetID + ":" + e))
	return e + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Service) checkHLSToken(assetID, tok string) bool {
	e, _, ok := strings.Cut(tok, ".")
	if !ok || len(tok) > 80 {
		return false
	}
	exp, err := strconv.ParseInt(e, 10, 64)
	if err != nil || s.now().Unix() >= exp {
		return false
	}
	return hmac.Equal([]byte(tok), []byte(s.hlsToken(assetID, time.Unix(exp, 0))))
}

func (s *Service) progressToken(assetID, sub string, exp time.Time) string {
	e := strconv.FormatInt(exp.Unix(), 10)
	mac := hmac.New(sha256.New, s.cfg.PlaybackKey)
	mac.Write([]byte("progress:v1:" + assetID + ":" + sub + ":" + e))
	return e + "." + sub + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Service) checkProgressToken(assetID, tok string) (string, bool) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return "", false
	}
	exp, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || s.now().Unix() >= exp {
		return "", false
	}
	if _, err := uuid.Parse(parts[1]); err != nil {
		return "", false
	}
	return parts[1], hmac.Equal([]byte(tok), []byte(s.progressToken(assetID, parts[1], time.Unix(exp, 0))))
}

type Playback struct {
	AssetID       string           `json:"assetId"`
	Kind          string           `json:"kind"`
	Status        string           `json:"status"`
	MasterURL     string           `json:"hlsUrl,omitempty"`
	PosterURL     string           `json:"posterUrl,omitempty"`
	Images        []ImageVariant   `json:"images,omitempty"`
	DurationMs    *int64           `json:"durationMs,omitempty"`
	Renditions    []RenditionState `json:"renditions,omitempty"`
	ResumeAtMs    int64            `json:"resumeAtMs"`
	ProgressToken string           `json:"progressToken,omitempty"`
	ExpiresAt     time.Time        `json:"expiresAt"`
}

type RenditionState struct {
	Name      string `json:"name"`
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
	Bandwidth int    `json:"bandwidth"`
}

type ImageVariant struct {
	Name   string `json:"name"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	URL    string `json:"url,omitempty"`
}

// imageRow is the persisted form (media.assets.image_variants); keys never leave the service.
type imageRow struct {
	Name   string `json:"name"`
	Key    string `json:"key"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

// Playback exchanges a core-issued play grant (the core decided this viewer
// may see this asset: public, connections, group or named people) for
// playback URLs. The media service does not second-guess audience rules; it
// enforces that the grant names this exact asset and is unexpired.
func (s *Service) Playback(ctx context.Context, grantToken, assetID string) (Playback, error) {
	claims, err := s.grants.Verify(grantToken)
	if err != nil || claims.Scope != grant.ScopePlay {
		s.metrics.Inc("media_grant_rejections_total", "scope", "play")
		return Playback{}, errUnauthorized
	}
	if claims.AssetID != assetID {
		s.audit(ctx, claims.Subject, "asset.play", assetID, "denied", "grant asset mismatch")
		return Playback{}, errNotFound
	}
	id, err := uuid.Parse(assetID)
	if err != nil {
		return Playback{}, errNotFound
	}
	var pb Playback
	var master, poster *string
	var images []imageRow
	err = s.db.QueryRow(ctx, `SELECT id::text, kind, status, duration_ms, master_playlist, poster_key, image_variants FROM media.assets WHERE id = $1 AND status <> 'deleted'`, id).
		Scan(&pb.AssetID, &pb.Kind, &pb.Status, &pb.DurationMs, &master, &poster, &images)
	if errors.Is(err, pgx.ErrNoRows) {
		return Playback{}, errNotFound
	}
	if err != nil {
		return Playback{}, err
	}
	if pb.Status != "ready" {
		return pb, nil // clients show processing / unavailable states
	}
	// Token lifetime covers a full viewing session of long-form content.
	life := 2 * time.Hour
	if pb.DurationMs != nil {
		if d := 2*time.Duration(*pb.DurationMs)*time.Millisecond + time.Hour; d > life {
			life = d
		}
	}
	if life > 7*24*time.Hour {
		life = 7 * 24 * time.Hour
	}
	exp := s.now().Add(life)
	pb.ExpiresAt = exp
	tok := s.hlsToken(assetID, exp)
	if master != nil {
		pb.MasterURL = fmt.Sprintf("%s/v1/hls/%s/master.m3u8?t=%s", s.cfg.PublicBaseURL, assetID, tok)
		rows, err := s.db.Query(ctx, `SELECT name, COALESCE(width,0), COALESCE(height,0), bandwidth FROM media.renditions WHERE asset_id = $1 ORDER BY bandwidth`, id)
		if err != nil {
			return Playback{}, err
		}
		for rows.Next() {
			var r RenditionState
			if err := rows.Scan(&r.Name, &r.Width, &r.Height, &r.Bandwidth); err != nil {
				rows.Close()
				return Playback{}, err
			}
			pb.Renditions = append(pb.Renditions, r)
		}
		rows.Close()
	}
	if poster != nil {
		if pb.PosterURL, err = s.deliveryURL(ctx, assetID, *poster, tok, 6*time.Hour); err != nil {
			return Playback{}, err
		}
	}
	for _, im := range images {
		u, err := s.deliveryURL(ctx, assetID, im.Key, tok, 6*time.Hour)
		if err != nil {
			return Playback{}, err
		}
		pb.Images = append(pb.Images, ImageVariant{Name: im.Name, Width: im.Width, Height: im.Height, URL: u})
	}
	_ = s.db.QueryRow(ctx, `SELECT position_ms FROM media.playback_progress WHERE owner_id = $1 AND asset_id = $2`, claims.Subject, id).Scan(&pb.ResumeAtMs)
	pb.ProgressToken = s.progressToken(assetID, claims.Subject, exp)
	s.metrics.Inc("media_playback_sessions_total", "kind", pb.Kind)
	return pb, nil
}

func (s *Service) deliveryURL(ctx context.Context, assetID, key, tok string, ttl time.Duration) (string, error) {
	if s.cfg.DeliveryMode == "cdn" {
		return fmt.Sprintf("%s/%s?t=%s", s.cfg.CDNBaseURL, key, tok), nil
	}
	return s.store.PresignGet(ctx, key, ttl)
}

// SaveProgress persists resume position for the viewer bound in the progress token.
func (s *Service) SaveProgress(ctx context.Context, assetID, tok string, positionMs int64) error {
	sub, ok := s.checkProgressToken(assetID, tok)
	if !ok {
		return errUnauthorized
	}
	if positionMs < 0 || positionMs > int64(7*24*time.Hour/time.Millisecond) {
		return errValidation("positionMs", "Position is out of range.")
	}
	_, err := s.db.Exec(ctx, `
		INSERT INTO media.playback_progress (owner_id, asset_id, position_ms) VALUES ($1,$2,$3)
		ON CONFLICT (owner_id, asset_id) DO UPDATE SET position_ms = EXCLUDED.position_ms, updated_at = now()`, sub, assetID, positionMs)
	return err
}

// ---------- HLS delivery ----------

var (
	renditionRe = regexp.MustCompile(`^[a-z0-9_]{1,16}$`)
	segmentRe   = regexp.MustCompile(`^(init(_[0-9]{1,2})?\.mp4|seg_[0-9]{5}\.m4s)$`)
)

// HLSFile resolves a playlist or segment request. Playlists are rewritten so
// every child URL carries authorization; segments are redirected to storage
// (presigned mode) — in CDN mode the edge serves them and this is the origin.
type HLSResult struct {
	Playlist []byte
	Redirect string
}

func (s *Service) HLS(ctx context.Context, assetID, rendition, file, tok string) (HLSResult, error) {
	if _, err := uuid.Parse(assetID); err != nil || !s.checkHLSToken(assetID, tok) {
		s.metrics.Inc("media_hls_rejections_total")
		return HLSResult{}, errNotFound
	}
	prefix := "hls/" + assetID + "/"
	var live bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media.assets WHERE id = $1 AND status = 'ready')`, assetID).Scan(&live); err != nil || !live {
		return HLSResult{}, errNotFound
	}
	switch {
	case rendition == "" && file == "master.m3u8":
		body, err := s.cachedPlaylist(ctx, prefix+"master.m3u8")
		if err != nil {
			return HLSResult{}, err
		}
		return HLSResult{Playlist: rewritePlaylist(body, func(uri string) (string, bool) {
			r, f, ok := strings.Cut(uri, "/")
			if !ok || !renditionRe.MatchString(r) || f != "index.m3u8" {
				return "", false
			}
			return fmt.Sprintf("%s/v1/hls/%s/%s/index.m3u8?t=%s", s.cfg.PublicBaseURL, assetID, r, tok), true
		})}, nil
	case renditionRe.MatchString(rendition) && file == "index.m3u8":
		body, err := s.cachedPlaylist(ctx, prefix+rendition+"/index.m3u8")
		if err != nil {
			return HLSResult{}, err
		}
		var rerr error
		out := rewritePlaylist(body, func(uri string) (string, bool) {
			if !segmentRe.MatchString(uri) {
				return "", false
			}
			key := prefix + rendition + "/" + uri
			if s.cfg.DeliveryMode == "cdn" {
				return fmt.Sprintf("%s/%s?t=%s", s.cfg.CDNBaseURL, key, tok), true
			}
			// Presigned per segment: no redirect round trip, which matters for
			// startup time on high-latency mobile links.
			u, err := s.store.PresignGet(ctx, key, 6*time.Hour)
			if err != nil {
				rerr = err
				return "", false
			}
			return u, true
		})
		if rerr != nil {
			return HLSResult{}, rerr
		}
		return HLSResult{Playlist: out}, nil
	case renditionRe.MatchString(rendition) && segmentRe.MatchString(file):
		u, err := s.store.PresignGet(ctx, path.Join("hls", assetID, rendition, file), 10*time.Minute)
		if err != nil {
			return HLSResult{}, err
		}
		return HLSResult{Redirect: u}, nil
	}
	return HLSResult{}, errNotFound
}

// rewritePlaylist maps every URI (plain lines and URI="..." attributes). Any
// URI the mapper rejects causes the line to be dropped — a playlist can never
// smuggle an arbitrary URL to clients.
func rewritePlaylist(body []byte, mapURI func(string) (string, bool)) []byte {
	var b strings.Builder
	sc := bufio.NewScanner(strings.NewReader(string(body)))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	uriAttr := regexp.MustCompile(`URI="([^"]*)"`)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
			continue
		case strings.HasPrefix(line, "#"):
			bad := false
			line = uriAttr.ReplaceAllStringFunc(line, func(m string) string {
				u, ok := mapURI(uriAttr.FindStringSubmatch(m)[1])
				if !ok {
					bad = true
					return m
				}
				return `URI="` + u + `"`
			})
			if bad {
				continue
			}
		default:
			u, ok := mapURI(line)
			if !ok {
				continue
			}
			line = u
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

// playlistCache keeps immutable published playlists in memory (LRU).
type playlistCache struct {
	mu    sync.Mutex
	max   int
	ll    *list.List
	items map[string]*list.Element
}

type cacheEntry struct {
	key  string
	body []byte
}

func newPlaylistCache(max int) *playlistCache {
	return &playlistCache{max: max, ll: list.New(), items: map[string]*list.Element{}}
}

func (s *Service) cachedPlaylist(ctx context.Context, key string) ([]byte, error) {
	c := s.playlist
	c.mu.Lock()
	if e, ok := c.items[key]; ok {
		c.ll.MoveToFront(e)
		body := e.Value.(*cacheEntry).body
		c.mu.Unlock()
		return body, nil
	}
	c.mu.Unlock()
	tmp, err := os.CreateTemp("", "pl-*")
	if err != nil {
		return nil, err
	}
	tmp.Close()
	defer os.Remove(tmp.Name())
	if _, err := s.store.Download(ctx, key, tmp.Name(), 4*MiB); err != nil {
		return nil, errNotFound
	}
	body, err := os.ReadFile(tmp.Name())
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.items[key] = c.ll.PushFront(&cacheEntry{key: key, body: body})
	if c.ll.Len() > c.max {
		last := c.ll.Back()
		c.ll.Remove(last)
		delete(c.items, last.Value.(*cacheEntry).key)
	}
	c.mu.Unlock()
	return body, nil
}

// ---------- images and deletion ----------

var variantRe = regexp.MustCompile(`^(poster|[a-z0-9]{2,8})$`)

// ImageURL resolves an image variant (or a video poster) for a holder of a
// core-issued play grant for that asset. Core mints windowed grants so the
// resulting URLs are stable and cacheable within a window.
func (s *Service) ImageURL(ctx context.Context, grantToken, assetID, variant string) (string, error) {
	claims, err := s.grants.Verify(grantToken)
	if err != nil || claims.Scope != grant.ScopePlay || claims.AssetID != assetID || !variantRe.MatchString(variant) {
		s.metrics.Inc("media_grant_rejections_total", "scope", "image")
		return "", errNotFound
	}
	id, err := uuid.Parse(assetID)
	if err != nil {
		return "", errNotFound
	}
	var poster *string
	var images []imageRow
	if err := s.db.QueryRow(ctx, `SELECT poster_key, image_variants FROM media.assets WHERE id = $1 AND status = 'ready'`, id).Scan(&poster, &images); err != nil {
		return "", errNotFound
	}
	key := ""
	if variant == "poster" && poster != nil {
		key = *poster
	}
	for _, im := range images {
		if im.Name == variant {
			key = im.Key
		}
	}
	if key == "" {
		return "", errNotFound
	}
	return s.deliveryURL(ctx, assetID, key, s.hlsToken(assetID, s.now().Add(6*time.Hour)), 6*time.Hour)
}

// VisualState is what the visual check currently makes of an asset.
type VisualState struct {
	// Check is "allow", "review", "block", or "" when the asset was never looked at.
	Check    string `json:"check"`
	Category string `json:"category"`
	Reason   string `json:"reason"`
}

// VisualReview returns the visual check's current verdict for an asset. It needs a manage
// grant from the core API naming the asset and its owner, the same as deletion: the
// verdict of an upload is nobody else's business.
func (s *Service) VisualReview(ctx context.Context, grantToken, assetID string) (VisualState, error) {
	claims, err := s.grants.Verify(grantToken)
	if err != nil || claims.Scope != grant.ScopeManage || claims.AssetID != assetID {
		return VisualState{}, errUnauthorized
	}
	id, err := uuid.Parse(assetID)
	if err != nil {
		return VisualState{}, errNotFound
	}
	var owner uuid.UUID
	var st VisualState
	if err := s.db.QueryRow(ctx, `SELECT owner_id, COALESCE(visual_check, ''), COALESCE(visual_category, ''), COALESCE(visual_reason, '')
		FROM media.assets WHERE id = $1 AND status = 'ready'`, id).Scan(&owner, &st.Check, &st.Category, &st.Reason); err != nil {
		return VisualState{}, errNotFound
	}
	if owner.String() != claims.Subject {
		return VisualState{}, errNotFound
	}
	return st, nil
}

// DeleteAsset removes an asset and all derived objects. Requires a manage
// grant from the core (issued to the owner, or by moderation / account deletion).
func (s *Service) DeleteAsset(ctx context.Context, grantToken, assetID string) error {
	claims, err := s.grants.Verify(grantToken)
	if err != nil || claims.Scope != grant.ScopeManage || claims.AssetID != assetID {
		return errUnauthorized
	}
	id, err := uuid.Parse(assetID)
	if err != nil {
		return errNotFound
	}
	var owner uuid.UUID
	var src string
	if err := s.db.QueryRow(ctx, `SELECT owner_id, source_key FROM media.assets WHERE id = $1`, id).Scan(&owner, &src); err != nil {
		return errNotFound
	}
	if owner.String() != claims.Subject {
		s.audit(ctx, claims.Subject, "asset.delete", assetID, "denied", "not owner")
		return errNotFound
	}
	if _, err := s.db.Exec(ctx, `UPDATE media.assets SET status = 'deleted', updated_at = now() WHERE id = $1`, id); err != nil {
		return err
	}
	for _, prefix := range []string{"hls/" + assetID + "/", "img/" + assetID + "/"} {
		if err := s.store.DeletePrefix(ctx, prefix); err != nil {
			return err
		}
	}
	if err := s.store.DeleteObject(ctx, src); err != nil {
		return err
	}
	s.playlist.purge("hls/" + assetID + "/")
	s.audit(ctx, claims.Subject, "asset.delete", assetID, "completed", "")
	return nil
}

func (c *playlistCache) purge(prefix string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, e := range c.items {
		if strings.HasPrefix(k, prefix) {
			c.ll.Remove(e)
			delete(c.items, k)
		}
	}
}
