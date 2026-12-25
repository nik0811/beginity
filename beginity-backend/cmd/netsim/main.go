// Command netsim runs the mobile network emulator as a standalone proxy for
// client test suites (web/Flutter). A loopback control API switches profiles
// and triggers blackouts or handovers at runtime:
//
//	netsim -listen 127.0.0.1:18333 -upstream 127.0.0.1:8333 -profile 4g-typ -control 127.0.0.1:18999
//	curl -XPOST '127.0.0.1:18999/profile?name=4g-poor'
//	curl -XPOST '127.0.0.1:18999/blackout?ms=3000'
//	curl -XPOST '127.0.0.1:18999/handover?ms=1500&to=4g-typ'
//	curl '127.0.0.1:18999/stats'
package main

import (
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/beginity/backend/internal/netsim"
)

func main() {
	var proxies multi
	flag.Var(&proxies, "pair", "listen=upstream (repeatable); all pairs share one emulated link per process")
	listen := flag.String("listen", "", "listen address")
	upstream := flag.String("upstream", "", "upstream address")
	profile := flag.String("profile", "4g-typ", "initial profile")
	control := flag.String("control", "127.0.0.1:18999", "control API (loopback only)")
	seed := flag.Uint64("seed", 1, "random seed for reproducible runs")
	flag.Parse()
	if *listen != "" {
		proxies = append(proxies, *listen+"="+*upstream)
	}
	pr, ok := netsim.Profiles[*profile]
	if !ok {
		log.Fatalf("unknown profile %q", *profile)
	}
	link := netsim.NewLink(pr, *seed)
	all := []*netsim.Link{link}
	for _, p := range proxies {
		l, u, _ := strings.Cut(p, "=")
		px, err := link.Listen(l, u)
		if err != nil {
			log.Fatal(err)
		}
		log.Printf("netsim %s -> %s profile=%s", px.Addr(), u, pr.Name)
	}
	if !strings.HasPrefix(*control, "127.0.0.1:") {
		log.Fatal("control API must bind to loopback")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /profile", func(w http.ResponseWriter, r *http.Request) {
		p, ok := netsim.Profiles[r.URL.Query().Get("name")]
		if !ok {
			http.Error(w, "unknown profile", 400)
			return
		}
		for _, px := range all {
			px.SetProfile(p)
		}
	})
	mux.HandleFunc("POST /blackout", func(w http.ResponseWriter, r *http.Request) {
		ms, _ := strconv.Atoi(r.URL.Query().Get("ms"))
		for _, px := range all {
			px.Blackout(time.Duration(ms) * time.Millisecond)
		}
	})
	mux.HandleFunc("POST /handover", func(w http.ResponseWriter, r *http.Request) {
		ms, _ := strconv.Atoi(r.URL.Query().Get("ms"))
		p, ok := netsim.Profiles[r.URL.Query().Get("to")]
		if !ok {
			http.Error(w, "unknown profile", 400)
			return
		}
		for _, px := range all {
			px.Handover(time.Duration(ms)*time.Millisecond, p)
		}
	})
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, _ *http.Request) {
		var out []netsim.Stats
		for _, px := range all {
			out = append(out, px.Stats())
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	log.Fatal(http.ListenAndServe(*control, mux))
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }
