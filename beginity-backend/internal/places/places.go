// Package places finds towns and cities by name for the location picker: every place in
// the world with a thousand people or more, so a member anywhere can pick where they are
// instead of typing it.
//
// The list (places.tsv.gz, built by gen/build.py) comes from GeoNames, https://www.geonames.org,
// licensed CC BY 4.0. That licence asks for credit where the data is used; see NOTICE.
package places

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"io"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"
)

//go:embed places.tsv.gz
var packed []byte

type place struct {
	// key is the label in plain lowercase letters, then other names the place is known by,
	// each word preceded by a space so a word can be matched from its first letter.
	key   string
	label string
}

var (
	load sync.Once
	all  []place // most populous first
)

func list() []place {
	load.Do(func() {
		zr, err := gzip.NewReader(bytes.NewReader(packed))
		if err != nil {
			return
		}
		raw, err := io.ReadAll(zr)
		if err != nil {
			return
		}
		// One string for the whole file; every key and label is a slice of it.
		text := string(raw)
		all = make([]place, 0, 170_000)
		for len(text) > 0 {
			line := text
			if i := strings.IndexByte(text, '\n'); i >= 0 {
				line, text = text[:i], text[i+1:]
			} else {
				text = ""
			}
			if tab := strings.IndexByte(line, '\t'); tab > 0 {
				all = append(all, place{key: " " + line[:tab], label: line[tab+1:]})
			}
		}
	})
	return all
}

// Count is how many places can be found.
func Count() int { return len(list()) }

var special = strings.NewReplacer("ı", "i", "ł", "l", "ø", "o", "đ", "d", "ß", "ss", "æ", "ae", "œ", "oe")

// fold reduces text to plain lowercase words: "São Paulo" and "sao  paulo" are the same.
func fold(text string) []string {
	t := transform.Chain(norm.NFKD, runes.Remove(runes.In(unicode.Mn)))
	plain, _, err := transform.String(t, strings.ToLower(text))
	if err != nil {
		plain = strings.ToLower(text)
	}
	plain = special.Replace(plain)
	return strings.FieldsFunc(plain, func(r rune) bool {
		return !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9')
	})
}

// Search returns up to limit places matching what was typed, as labels such as
// "Pune, India". Every word typed must begin a word of the place: its name, its region or
// country, or another name it goes by ("bangalore" finds Bengaluru, "york united" finds
// New York City). Places whose name starts with the text come first; within that, the most
// populous first. Fewer than two letters match nothing.
func Search(query string, limit int) []string {
	words := fold(query)
	if len(strings.Join(words, "")) < 2 || limit <= 0 {
		return []string{}
	}
	needles := make([]string, len(words))
	for i, w := range words {
		needles[i] = " " + w
	}
	whole := " " + strings.Join(words, " ")
	starts, others := make([]string, 0, limit), make([]string, 0, limit)
scan:
	for _, p := range list() {
		for _, n := range needles {
			if !strings.Contains(p.key, n) {
				continue scan
			}
		}
		if strings.HasPrefix(p.key, whole) {
			if starts = append(starts, p.label); len(starts) == limit {
				break
			}
		} else if len(others) < limit {
			others = append(others, p.label)
		}
	}
	if room := limit - len(starts); room < len(others) {
		others = others[:room]
	}
	return append(starts, others...)
}
