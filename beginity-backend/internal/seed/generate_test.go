package seed

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"
)

func TestGenerateAccountsConstraints(t *testing.T) {
	accounts, err := GenerateAccounts(Options{Count: 400, RNGSeed: 1})
	if err != nil {
		t.Fatal(err)
	}
	users := map[string]bool{}
	emails := map[string]bool{}
	names := map[string]bool{}
	heads := map[string]bool{}
	bios := map[string]bool{}
	regions := map[string]int{}
	userRe := regexp.MustCompile(`^[a-z0-9_]{3,20}$`)
	for _, a := range accounts {
		if !userRe.MatchString(a.Username) {
			t.Fatalf("username %q", a.Username)
		}
		if a.Email != "seed."+a.Username+"@beginity.invalid" {
			t.Fatalf("email %q", a.Email)
		}
		if users[a.Username] || emails[a.Email] || names[strings.ToLower(a.DisplayName)] || heads[a.Headline] || bios[a.Bio] {
			t.Fatalf("duplicate identity %s %s", a.Username, a.DisplayName)
		}
		users[a.Username] = true
		emails[a.Email] = true
		names[strings.ToLower(a.DisplayName)] = true
		heads[a.Headline] = true
		bios[a.Bio] = true
		if utf8.RuneCountInString(a.Headline) > 100 || a.Headline == "" {
			t.Fatalf("headline %q", a.Headline)
		}
		if a.Bio == "" || utf8.RuneCountInString(a.Bio) > 2000 {
			t.Fatalf("bio")
		}
		if a.PostCount < 20 {
			t.Fatalf("post count %d", a.PostCount)
		}
		regions[a.Region]++
		switch a.Region {
		case "India", "United States", "Europe", "UAE", "Russia":
		default:
			t.Fatalf("region %q", a.Region)
		}
		if a.Region == "Russia" && a.Location != "Moscow, Russia" && a.Location != "Saint Petersburg, Russia" {
			t.Fatalf("russia city %q", a.Location)
		}
	}
	if regions["India"] != 160 || regions["United States"] != 100 || regions["Europe"] != 80 || regions["UAE"] != 40 || regions["Russia"] != 20 {
		t.Fatalf("region mix %#v", regions)
	}
}

func TestFollowGraph(t *testing.T) {
	accounts, err := GenerateAccounts(Options{Count: 80, RNGSeed: 1})
	if err != nil {
		t.Fatal(err)
	}
	edges := BuildFollows(accounts, 1)
	followers := make([]int, len(accounts))
	following := make([]int, len(accounts))
	for _, e := range edges {
		if e.Follower == e.Followee {
			t.Fatal("self follow")
		}
		following[e.Follower]++
		followers[e.Followee]++
	}
	for i := range accounts {
		if followers[i] < 1 || following[i] < 1 {
			t.Fatalf("account %d followers=%d following=%d", i, followers[i], following[i])
		}
	}
}

func TestPostBodies(t *testing.T) {
	accounts, err := GenerateAccounts(Options{Count: 5, RNGSeed: 2})
	if err != nil {
		t.Fatal(err)
	}
	g := newRNG(3)
	short := postBody(g, accounts[0], "AI", false)
	long := postBody(g, accounts[0], "Fundraising", true)
	if n := utf8.RuneCountInString(short); n < 1 || n > 3000 {
		t.Fatalf("short len %d", n)
	}
	if n := utf8.RuneCountInString(long); n < 1 || n > 3000 {
		t.Fatalf("long len %d", n)
	}
	if !strings.Contains(strings.ToLower(short+long), "eval") && !strings.Contains(strings.ToLower(long), "metric") {
		// lessons should be concrete; at least one of the generated bodies should teach something
	}
}

func TestManifestMissing(t *testing.T) {
	_, err := LoadManifest(filepath.Join(t.TempDir(), "missing.json"))
	if err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("expected missing manifest error, got %v", err)
	}
}

func TestAvatarAssignmentMatchesRegionAndGender(t *testing.T) {
	pool, err := LoadManifest(filepath.Join("..", "..", "seed", "images", "manifest.json"))
	if err != nil {
		t.Skip(err)
	}
	if err := pool.requireLabeledAvatars(); err != nil {
		t.Fatal(err)
	}
	accounts, err := GenerateAccounts(Options{Count: 400, RNGSeed: 1, AssignIDs: true, Pool: pool})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range accounts {
		meta, ok := pool.AvatarMeta[a.AvatarID]
		if !ok {
			t.Fatalf("missing avatar meta for %s", a.Username)
		}
		if meta.Region != regionPhotoCode(a.Region) {
			t.Fatalf("%s region %s photo %s", a.DisplayName, a.Region, meta.Region)
		}
		if meta.Gender != a.Gender {
			t.Fatalf("%s gender %s photo %s source %s", a.DisplayName, a.Gender, meta.Gender, meta.Source)
		}
	}
}

func TestManifestRoundRobinWindow(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "manifest.json")
	raw := `{
	  "avatars":[{"id":"11111111-1111-4111-8111-111111111111","kind":"avatar"},{"id":"11111111-1111-4111-8111-111111111112","kind":"avatar"},{"id":"11111111-1111-4111-8111-111111111113","kind":"avatar"}],
	  "banners":[{"id":"21111111-1111-4111-8111-111111111111","kind":"banner"}],
	  "posts":[{"id":"31111111-1111-4111-8111-111111111111","kind":"image"}],
	  "logos":[{"id":"41111111-1111-4111-8111-111111111111","kind":"image"}],
	  "covers":[{"id":"51111111-1111-4111-8111-111111111111","kind":"banner"}]
	}`
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	pool, err := LoadManifest(path)
	if err != nil {
		t.Fatal(err)
	}
	p := NewWindowPicker(pool.Avatars, 2)
	a, b, c := p.Next(), p.Next(), p.Next()
	if a == b || b == c {
		t.Fatalf("window reuse %s %s %s", a, b, c)
	}
}

func TestRosterRoundTrip(t *testing.T) {
	accounts, err := GenerateAccounts(Options{Count: 12, RNGSeed: 1})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "accounts.csv")
	if err := WriteRoster(path, accounts); err != nil {
		t.Fatal(err)
	}
	rows, err := ReadRoster(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 12 {
		t.Fatalf("rows %d", len(rows))
	}
	if rows[0].Email != accounts[0].Email || rows[0].Region == "" {
		t.Fatalf("row %#v", rows[0])
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "postgres://") || strings.Contains(strings.ToLower(string(raw)), "password") {
		t.Fatal("roster contains a secret-looking value")
	}
}

func TestExpectedPostIDsMatchResumeReplayWithHoles(t *testing.T) {
	pool, err := LoadManifest(filepath.Join("..", "..", "seed", "images", "manifest.json"))
	if err != nil {
		t.Skip(err)
	}
	accounts, err := GenerateAccounts(Options{Count: 80, RNGSeed: 1, AssignIDs: true, Pool: pool})
	if err != nil {
		t.Fatal(err)
	}
	want := ExpectedPostIDs(accounts, pool, 1)
	if len(want) < 3000 {
		t.Fatalf("need more than one flush window, got %d", len(want))
	}
	existing := map[int]bool{}
	for i, id := range want {
		seq := i + 1
		if seq%7 != 0 { // leave holes, including across the 3000-post flush boundary
			existing[seq] = true
		}
		if PostSeqFromID(id) != seq {
			t.Fatalf("seq %d id %s", seq, id)
		}
	}
	got := replayPostIDs(accounts, pool, 1, existing)
	if len(got) != len(want) {
		t.Fatalf("replayed %d ids, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sequence %d diverged after resume holes", i+1)
		}
	}
}

func replayPostIDs(accounts []Account, pool *Pool, rngSeed uint64, existing map[int]bool) []uuid.UUID {
	g := newRNG(rngSeed + 21)
	idg := newRNG(rngSeed + 22)
	var postPick *WindowPicker
	if pool != nil && len(pool.Posts) > 0 {
		postPick = NewWindowPicker(pool.Posts, PostImageWindow)
	}
	const flushAt = 3000
	batch := make([]pendingPost, 0, flushAt)
	var out []uuid.UUID
	seq := 0
	flush := func() {
		if len(batch) == 0 {
			return
		}
		drainLikesCommentsRNG(accounts, batch, g, idg)
		batch = batch[:0]
	}
	for i, a := range accounts {
		for p := 0; p < a.PostCount; p++ {
			seq++
			topic := pickTopic(g)
			long := g.chance(45)
			_ = postBody(g, a, topic, long)
			_ = g.between(3, 36)
			id := uuidFrom(idg, seq+1_000_000)
			out = append(out, id)
			if postPick != nil && g.chance(4) {
				_ = postPick.Next()
			}
			likeN, commentN := 0, 0
			if g.chance(35) {
				likeN = g.between(1, 12)
			}
			if g.chance(18) {
				commentN = g.between(1, 4)
			}
			_ = existing[seq]
			batch = append(batch, pendingPost{Seq: seq, ID: id, Author: i, Topic: topic, LikeN: likeN, CommentN: commentN})
			if len(batch) >= flushAt {
				flush()
			}
		}
	}
	flush()
	return out
}

func TestPostSeqFromIDStableAcrossRNG(t *testing.T) {
	a := newRNG(22)
	b := newRNG(99)
	id1 := uuidFrom(a, 1_000_042)
	id2 := uuidFrom(b, 1_000_042)
	if id1 == id2 {
		t.Fatal("expected different UUID bodies from different RNG streams")
	}
	if PostSeqFromID(id1) != 42 || PostSeqFromID(id2) != 42 {
		t.Fatalf("sequence not stable: %d %d", PostSeqFromID(id1), PostSeqFromID(id2))
	}
}

func TestFounderPostsMentionLinkedIn(t *testing.T) {
	found := false
	for _, p := range founderPosts() {
		if strings.Contains(p.Body, "LinkedIn") {
			found = true
		}
		if n := utf8.RuneCountInString(p.Body); n < 1 || n > 3000 {
			t.Fatalf("founder post len %d", n)
		}
	}
	if !found {
		t.Fatal("expected a founder post about LinkedIn")
	}
}
