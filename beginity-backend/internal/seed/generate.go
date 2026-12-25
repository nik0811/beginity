package seed

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

type Account struct {
	Index       int
	ID          uuid.UUID
	Email       string
	Username    string
	DisplayName string
	Headline    string
	Bio         string
	Location    string
	Region      string
	Domain      string
	MemberType  string
	Company     string
	Gender      string
	Goals       []string
	Skills      []string
	Interests   []string
	Experience  string
	Batch       int
	AvatarID    uuid.UUID
	BannerID    uuid.UUID
	PostCount   int
	CreatedAt   time.Time
}

type Options struct {
	Count     int
	RNGSeed   uint64
	Batches   int
	Now       time.Time
	AssignIDs bool
	Pool      *Pool
}

func GenerateAccounts(opt Options) ([]Account, error) {
	if opt.Count <= 0 {
		opt.Count = DefaultCount
	}
	if opt.RNGSeed == 0 {
		opt.RNGSeed = DefaultRNGSeed
	}
	if opt.Now.IsZero() {
		opt.Now = time.Now().UTC()
	}
	batchSize := DefaultBatchSize
	if opt.Count < batchSize {
		batchSize = opt.Count
	}
	g := newRNG(opt.RNGSeed)
	takenUser := map[string]bool{}
	takenName := map[string]bool{}
	takenHead := map[string]bool{}
	takenBio := map[string]bool{}
	out := make([]Account, opt.Count)

	var banners *WindowPicker
	avatarPick := map[string]*WindowPicker{}
	if opt.AssignIDs {
		if opt.Pool == nil {
			return nil, fmt.Errorf("image pool is required to assign photos")
		}
		if err := opt.Pool.requireLabeledAvatars(); err != nil {
			return nil, err
		}
		for _, key := range opt.Pool.avatarKeys() {
			avatarPick[key] = NewWindowPicker(opt.Pool.AvatarsByKey[key], AvatarWindow)
		}
		banners = NewWindowPicker(opt.Pool.Banners, BannerWindow)
	}

	idRNG := newRNG(opt.RNGSeed + 99)
	for i := 0; i < opt.Count; i++ {
		reg := regionForIndex(i, opt.Count)
		gender := "m"
		if g.chance(50) {
			gender = "f"
		}
		firsts, lasts := namesFor(reg.Name, gender)
		first := g.pick(firsts)
		last := genderedLast(reg.Name, gender, g.pick(lasts))
		display := uniqueDisplay(first, last, i+1, takenName)
		user := usernameFrom(first, last, i+1, takenUser)
		domain := domains[g.weighted([]int{16, 14, 10, 8, 6, 6, 6, 7, 10, 7, 5, 5})]
		member := memberTypes[g.weighted([]int{42, 12, 10, 18, 6, 8, 4})]
		city := g.pick(reg.Cities)
		company := companyName(g, domain, i+1)
		acc := Account{
			Index:       i,
			ID:          uuidFrom(idRNG, i),
			Username:    user,
			DisplayName: display,
			Location:    city,
			Region:      reg.Name,
			Domain:      domain,
			MemberType:  member,
			Company:     company,
			Gender:      gender,
			Batch:       i/batchSize + 1,
			CreatedAt:   opt.Now.Add(-time.Duration(g.between(2, 400)) * 24 * time.Hour).Add(-time.Duration(g.intn(86400)) * time.Second),
		}
		acc.Email = seedEmail(user)
		acc.Headline = uniqueText(headlineFor(g, member, domain, company, city), acc.Username, 100, takenHead)
		acc.Bio = uniqueText(bioFor(g, acc), acc.Username, 2000, takenBio)
		acc.Experience = experienceFor(g, acc)
		acc.Goals = goalsFor(g, member)
		acc.Skills = skillsFor(g, domain, member)
		acc.Interests = interestsFor(g, domain)
		acc.PostCount = postCount(g)
		if opt.AssignIDs {
			key := regionPhotoCode(reg.Name) + "|" + gender
			pick := avatarPick[key]
			if pick == nil {
				return nil, fmt.Errorf("no %s portraits for region %s", gender, reg.Name)
			}
			acc.AvatarID = pick.Next()
			acc.BannerID = banners.Next()
		}
		if err := validateAccount(acc); err != nil {
			return nil, fmt.Errorf("account %d: %w", i, err)
		}
		out[i] = acc
	}
	return out, nil
}

func uuidFrom(g *rng, i int) uuid.UUID {
	var b [16]byte
	for j := 0; j < 16; j++ {
		b[j] = byte(g.intn(256))
	}
	// RFC 4122 variant/version 4, plus index bytes so collisions are vanishingly rare.
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	b[12] = byte(i >> 24)
	b[13] = byte(i >> 16)
	b[14] = byte(i >> 8)
	b[15] = byte(i)
	id, err := uuid.FromBytes(b[:])
	if err != nil {
		return uuid.New()
	}
	return id
}

// PostSeqFromID recovers the generator sequence stored in the last four UUID
// bytes. Resume must skip by this sequence: regenerated UUIDs can change when
// like/comment RNG draws are skipped, but the sequence bytes stay stable.
func PostSeqFromID(id uuid.UUID) int {
	n := int(id[12])<<24 | int(id[13])<<16 | int(id[14])<<8 | int(id[15])
	return n - 1_000_000
}

func uniqueText(base, key string, max int, taken map[string]bool) string {
	cand := clip(base, max)
	if !taken[strings.ToLower(cand)] {
		taken[strings.ToLower(cand)] = true
		return cand
	}
	suffix := " · " + key
	keep := max - utf8.RuneCountInString(suffix)
	if keep < 8 {
		keep = 8
	}
	cand = clip(clip(base, keep)+suffix, max)
	taken[strings.ToLower(cand)] = true
	return cand
}

func validateAccount(a Account) error {
	if !usernameRe.MatchString(a.Username) {
		return fmt.Errorf("username %q", a.Username)
	}
	if a.Email != seedEmail(a.Username) {
		return fmt.Errorf("email %q", a.Email)
	}
	if n := len([]rune(a.DisplayName)); n < 2 || n > 60 {
		return fmt.Errorf("display name length")
	}
	if len([]rune(a.Headline)) > 100 {
		return fmt.Errorf("headline too long")
	}
	if len([]rune(a.Bio)) > 2000 || a.Bio == "" {
		return fmt.Errorf("bio")
	}
	if len(a.Location) > 120 || a.Location == "" {
		return fmt.Errorf("location")
	}
	if len([]rune(a.Experience)) > 2000 || a.Experience == "" {
		return fmt.Errorf("experience")
	}
	if len(a.Goals) == 0 || len(a.Goals) > 10 {
		return fmt.Errorf("goals")
	}
	if len(a.Skills) == 0 || len(a.Skills) > 20 {
		return fmt.Errorf("skills")
	}
	if len(a.Interests) == 0 || len(a.Interests) > 20 {
		return fmt.Errorf("interests")
	}
	return nil
}

// FollowEdge is a directed follow.
type FollowEdge struct {
	Follower int
	Followee int
}

// BuildFollows gives every account at least one follower and one following,
// with extra edges drawn from a power-law so a few profiles look well known.
func BuildFollows(accounts []Account, rngSeed uint64) []FollowEdge {
	n := len(accounts)
	if n < 2 {
		return nil
	}
	g := newRNG(rngSeed + 7)
	seen := map[[2]int]bool{}
	var edges []FollowEdge
	add := func(a, b int) {
		if a == b || a < 0 || b < 0 || a >= n || b >= n {
			return
		}
		k := [2]int{a, b}
		if seen[k] {
			return
		}
		seen[k] = true
		edges = append(edges, FollowEdge{Follower: a, Followee: b})
	}
	// Cycle guarantees 1 follower and 1 following each.
	for i := 0; i < n; i++ {
		add(i, (i+1)%n)
	}
	for i := 0; i < n; i++ {
		extra := followBudget(g)
		for k := 0; k < extra; k++ {
			// Preferential attachment: lower index is more popular.
			rank := g.intn(n)
			if g.chance(55) {
				rank = g.intn(g.intn(n) + 1)
			}
			add(i, rank)
		}
	}
	return edges
}

func followBudget(g *rng) int {
	switch {
	case g.chance(70):
		return g.between(0, 6)
	case g.chance(67): // of remaining ~20%
		return g.between(7, 30)
	case g.chance(80):
		return g.between(31, 120)
	default:
		return g.between(121, 400)
	}
}

func FollowFounder(n int, rngSeed uint64) []int {
	g := newRNG(rngSeed + 11)
	var out []int
	for i := 0; i < n; i++ {
		if i%7 == 0 || g.chance(8) {
			out = append(out, i)
		}
	}
	if len(out) == 0 && n > 0 {
		out = append(out, 0)
	}
	return out
}
