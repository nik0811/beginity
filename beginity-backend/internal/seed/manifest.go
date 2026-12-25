package seed

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/google/uuid"
)

// Manifest is the image-pool contract produced by the image worker.
// Each id is a media.assets UUID whose WebP variants are already stored.
type Manifest struct {
	Avatars []ManifestItem `json:"avatars"`
	Banners []ManifestItem `json:"banners"`
	Posts   []ManifestItem `json:"posts"`
	Logos   []ManifestItem `json:"logos"`
	Covers  []ManifestItem `json:"covers"`
}

type ManifestItem struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Region string `json:"region,omitempty"`
	Gender string `json:"gender,omitempty"`
	Source string `json:"source,omitempty"`
}

type Pool struct {
	Avatars       []uuid.UUID
	AvatarsByKey  map[string][]uuid.UUID
	AvatarMeta    map[uuid.UUID]ManifestItem
	Banners       []uuid.UUID
	Posts         []uuid.UUID
	Logos         []uuid.UUID
	Covers        []uuid.UUID
}

func LoadManifest(path string) (*Pool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("image pool manifest missing at %s: the image worker must write {\"avatars\":[{\"id\":\"...\",\"kind\":\"avatar\"}], \"banners\":[...], \"posts\":[...], \"logos\":[...], \"covers\":[...]} before seed can assign photos; refusing to invent assets", path)
		}
		return nil, fmt.Errorf("read image pool manifest: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("image pool manifest at %s is not valid JSON: %w", path, err)
	}
	p := &Pool{AvatarsByKey: map[string][]uuid.UUID{}, AvatarMeta: map[uuid.UUID]ManifestItem{}}
	var err2 error
	if p.Avatars, err2 = parseItems("avatars", m.Avatars, "avatar"); err2 != nil {
		return nil, err2
	}
	for _, it := range m.Avatars {
		id, err := uuid.Parse(it.ID)
		if err != nil {
			return nil, err
		}
		p.AvatarMeta[id] = it
		if it.Region != "" && (it.Gender == "m" || it.Gender == "f") {
			key := it.Region + "|" + it.Gender
			p.AvatarsByKey[key] = append(p.AvatarsByKey[key], id)
		}
	}
	if p.Banners, err2 = parseItems("banners", m.Banners, "banner"); err2 != nil {
		return nil, err2
	}
	if p.Posts, err2 = parseItems("posts", m.Posts, "image", "banner"); err2 != nil {
		return nil, err2
	}
	if p.Logos, err2 = parseItems("logos", m.Logos, "avatar", "image"); err2 != nil {
		return nil, err2
	}
	if p.Covers, err2 = parseItems("covers", m.Covers, "banner", "image"); err2 != nil {
		return nil, err2
	}
	if len(p.Avatars) == 0 || len(p.Banners) == 0 {
		return nil, fmt.Errorf("image pool manifest at %s needs at least one avatar and one banner id", path)
	}
	return p, nil
}

func parseItems(field string, items []ManifestItem, kinds ...string) ([]uuid.UUID, error) {
	allow := map[string]bool{}
	for _, k := range kinds {
		allow[k] = true
	}
	out := make([]uuid.UUID, 0, len(items))
	seen := map[uuid.UUID]bool{}
	for i, it := range items {
		if it.ID == "" || !uuidRe.MatchString(it.ID) {
			return nil, fmt.Errorf("manifest %s[%d]: id must be a media asset UUID", field, i)
		}
		id, err := uuid.Parse(it.ID)
		if err != nil {
			return nil, fmt.Errorf("manifest %s[%d]: %w", field, i, err)
		}
		if it.Kind != "" && !allow[it.Kind] && it.Kind != field && it.Kind != fieldKind(field) {
			return nil, fmt.Errorf("manifest %s[%d]: kind %q is not valid for this pool", field, i, it.Kind)
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

func fieldKind(field string) string {
	switch field {
	case "avatars":
		return "avatar"
	case "banners":
		return "banner"
	case "posts":
		return "image"
	case "logos":
		return "image"
	case "covers":
		return "banner"
	}
	return ""
}

// WindowPicker assigns pool IDs round-robin while skipping IDs used inside the
// recent window, so the same face is not reused in a short feed.
type WindowPicker struct {
	ids    []uuid.UUID
	window int
	next   int
	recent []uuid.UUID
}

func NewWindowPicker(ids []uuid.UUID, window int) *WindowPicker {
	if window < 1 {
		window = 1
	}
	if window >= len(ids) && len(ids) > 0 {
		window = len(ids) - 1
		if window < 1 {
			window = 1
		}
	}
	return &WindowPicker{ids: ids, window: window}
}

func (p *WindowPicker) Next() uuid.UUID {
	if len(p.ids) == 0 {
		return uuid.Nil
	}
	n := len(p.ids)
	for try := 0; try < n; try++ {
		id := p.ids[p.next%n]
		p.next++
		if !p.inRecent(id) {
			p.push(id)
			return id
		}
	}
	id := p.ids[p.next%n]
	p.next++
	p.push(id)
	return id
}

func (p *WindowPicker) inRecent(id uuid.UUID) bool {
	for _, r := range p.recent {
		if r == id {
			return true
		}
	}
	return false
}

func (p *WindowPicker) push(id uuid.UUID) {
	p.recent = append(p.recent, id)
	if len(p.recent) > p.window {
		p.recent = p.recent[len(p.recent)-p.window:]
	}
}

func (p *Pool) avatarKeys() []string {
	keys := make([]string, 0, len(p.AvatarsByKey))
	for k := range p.AvatarsByKey {
		keys = append(keys, k)
	}
	return keys
}

func (p *Pool) requireLabeledAvatars() error {
	need := []string{"in|m", "in|f", "us|m", "us|f", "eu|m", "eu|f", "ae|m", "ae|f", "ru|m", "ru|f"}
	for _, key := range need {
		if len(p.AvatarsByKey[key]) == 0 {
			return fmt.Errorf("image pool is missing labeled portraits for %s; refusing to assign unmatched photos", key)
		}
	}
	return nil
}

func (p *Pool) AllIDs() []uuid.UUID {
	seen := map[uuid.UUID]bool{}
	var out []uuid.UUID
	add := func(ids []uuid.UUID) {
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	add(p.Avatars)
	add(p.Banners)
	add(p.Posts)
	add(p.Logos)
	add(p.Covers)
	return out
}
