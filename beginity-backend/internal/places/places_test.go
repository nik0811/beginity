package places

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSearchFindsPlacesWorldwide(t *testing.T) {
	if Count() < 150_000 {
		t.Fatalf("only %d places loaded", Count())
	}
	first := func(q string) string {
		t.Helper()
		got := Search(q, 10)
		if len(got) == 0 {
			t.Fatalf("%q found nothing", q)
		}
		return got[0]
	}
	for q, want := range map[string]string{
		"pune":            "Pune, India",
		"Pun":             "Pune, India",
		"dubai":           "Dubai, United Arab Emirates",
		"new york":        "New York City, United States",
		"são paulo":       "São Paulo, Brazil",
		"sao paulo":       "São Paulo, Brazil",
		"  SAO   PAULO ":  "São Paulo, Brazil",
		"zurich":          "Zürich, Switzerland",
		"nairobi":         "Nairobi, Kenya",
		"reykjavik":       "Reykjavík, Iceland",
		"ulaanbaatar":     "Ulan Bator, Mongolia",
		"satara":          "Satara, India",
		"singapore":       "Singapore",
		"hong kong":       "Hong Kong",
		"bangalore":       "Bengaluru, India", // the name people still use
		"bombay":          "Mumbai, India",
		"saigon":          "Ho Chi Minh City, Vietnam",
		"panaji":          "Panjim, India", // a smaller town found by its other name
		"gurgaon":         "Gurugram, India",
		"springfield ill": "Springfield, Illinois, United States",
		"york united sta": "New York City, United States", // words in any order
		"paris fr":        "Paris, France",
	} {
		if got := first(q); got != want {
			t.Errorf("%q: got %q, want %q (all: %v)", q, got, want, Search(q, 5))
		}
	}
	// A name shared by many places lists the big ones first and tells them apart.
	san := Search("san", 8)
	if len(san) != 8 || san[0] != "Santiago, Chile" || !slices.Contains(san, "San Diego, California, United States") {
		t.Errorf("san: %v", san)
	}
	for _, label := range Search("springfield", 20) {
		if !strings.HasPrefix(label, "Springfield") {
			t.Errorf("a place starting with the text should come before %q", label)
			break
		}
	}
	// Nothing for too little text, a limit of zero, or gibberish; never nil (it is sent as a list).
	for _, q := range []string{"", "p", " ! ", "zzqqxxyy"} {
		if got := Search(q, 10); got == nil || len(got) != 0 {
			t.Errorf("%q: %v", q, got)
		}
	}
	if got := Search("pune", 0); len(got) != 0 {
		t.Errorf("limit 0: %v", got)
	}
	if got := Search("a b", 10); len(got) != 0 {
		t.Logf("two single letters: %v", got) // allowed: two letters in all
	}
}

func TestSearchIsFastEnoughToRunOnEveryKeystroke(t *testing.T) {
	Count() // load outside the timing
	start := time.Now()
	const rounds = 50
	for range rounds {
		Search("zzqqxxyy", 10) // the worst case: nothing matches, so every place is looked at
	}
	if per := time.Since(start) / rounds; per > 50*time.Millisecond {
		t.Fatalf("a search that matches nothing took %s", per)
	} else {
		t.Logf("worst case %s per search", per)
	}
}
