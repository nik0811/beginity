// Package netsim is a TCP-level mobile network emulator used by the media
// test suites. It sits between a client and a server and applies:
//
//   - latency and jitter (order-preserving, per direction),
//   - a shared uplink/downlink bandwidth cap (one radio link for all sockets),
//   - packet-loss effects: retransmission stalls proportional to the loss rate,
//   - random connection resets, and
//   - blackouts (all sockets killed, new ones refused) to model Wi-Fi ⇄ LTE
//     handovers, tunnels and elevator dead zones.
//
// It works in unprivileged CI. It emulates the effects of packet loss on a TCP
// stream rather than dropping individual IP packets; for kernel-level loss use
// deploy/netem/netem.sh (tc netem) on a Linux runner with NET_ADMIN.
package netsim

import (
	"context"
	"errors"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

type Profile struct {
	Name        string
	RTT         time.Duration
	Jitter      time.Duration
	UpKbps      int     // client → server
	DownKbps    int     // server → client
	Loss        float64 // packet loss ratio, e.g. 0.02
	ResetPerMB  float64 // probability a connection is reset per MB transferred
	MaxConnLife time.Duration
}

// Profiles approximate measured mobile conditions (uplink is the bottleneck for uploads).
var Profiles = map[string]Profile{
	"wifi":     {Name: "wifi", RTT: 20 * time.Millisecond, Jitter: 5 * time.Millisecond, UpKbps: 40000, DownKbps: 80000},
	"4g-good":  {Name: "4g-good", RTT: 50 * time.Millisecond, Jitter: 15 * time.Millisecond, UpKbps: 12000, DownKbps: 30000, Loss: 0.002},
	"4g-typ":   {Name: "4g-typ", RTT: 90 * time.Millisecond, Jitter: 30 * time.Millisecond, UpKbps: 5000, DownKbps: 12000, Loss: 0.01, ResetPerMB: 0.01},
	"4g-poor":  {Name: "4g-poor", RTT: 180 * time.Millisecond, Jitter: 80 * time.Millisecond, UpKbps: 1500, DownKbps: 3000, Loss: 0.03, ResetPerMB: 0.05},
	"3g-edge":  {Name: "3g-edge", RTT: 400 * time.Millisecond, Jitter: 150 * time.Millisecond, UpKbps: 384, DownKbps: 800, Loss: 0.05, ResetPerMB: 0.10},
	"unshaped": {Name: "unshaped"},
}

type Stats struct {
	Conns, Resets, Blackouts, Refused, BytesUp, BytesDown, Stalls int64
}

// Link is one emulated radio link. Several proxies (e.g. API and object
// storage endpoints) can share a link so they compete for the same bandwidth
// and fail together during a blackout, as on a real phone.
type Link struct {
	mu       sync.Mutex
	profile  Profile
	up, down *bucket
	conns    map[net.Conn]struct{}
	dark     time.Time

	stats struct{ conns, resets, blackouts, refused, up, down, stalls atomic.Int64 }
	rng   *rand.Rand
	rngMu sync.Mutex
}

func NewLink(p Profile, seed uint64) *Link {
	l := &Link{conns: map[net.Conn]struct{}{}, rng: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))}
	l.SetProfile(p)
	return l
}

type Proxy struct {
	*Link
	upstream string
	ln       net.Listener
}

// Listen starts a proxy on its own link.
func Listen(addr, upstream string, p Profile, seed uint64) (*Proxy, error) {
	return NewLink(p, seed).Listen(addr, upstream)
}

// Listen starts another proxy on this link.
func (l *Link) Listen(addr, upstream string) (*Proxy, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	px := &Proxy{Link: l, upstream: upstream, ln: ln}
	go px.accept()
	return px, nil
}

func (p *Proxy) Addr() string { return p.ln.Addr().String() }
func (p *Proxy) Close() error {
	err := p.ln.Close()
	p.killAll()
	return err
}

func (p *Link) SetProfile(pr Profile) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.profile = pr
	p.up = newBucket(pr.UpKbps)
	p.down = newBucket(pr.DownKbps)
}

func (p *Link) Profile() Profile { p.mu.Lock(); defer p.mu.Unlock(); return p.profile }

// Blackout kills every open connection and refuses new ones for d.
func (p *Link) Blackout(d time.Duration) {
	p.mu.Lock()
	p.dark = time.Now().Add(d)
	p.mu.Unlock()
	p.stats.blackouts.Add(1)
	p.killAll()
}

// Handover models a Wi-Fi ⇄ cellular switch: a short blackout, then new link conditions.
func (p *Link) Handover(gap time.Duration, next Profile) {
	p.Blackout(gap)
	p.SetProfile(next)
}

func (p *Link) Stats() Stats {
	return Stats{p.stats.conns.Load(), p.stats.resets.Load(), p.stats.blackouts.Load(), p.stats.refused.Load(), p.stats.up.Load(), p.stats.down.Load(), p.stats.stalls.Load()}
}

func (p *Link) killAll() {
	p.mu.Lock()
	cs := make([]net.Conn, 0, len(p.conns))
	for c := range p.conns {
		cs = append(cs, c)
	}
	p.mu.Unlock()
	for _, c := range cs {
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.SetLinger(0) // RST, like a radio link disappearing
		}
		_ = c.Close()
	}
}

func (p *Link) float() float64 { p.rngMu.Lock(); defer p.rngMu.Unlock(); return p.rng.Float64() }

func (p *Proxy) accept() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		dark := time.Now().Before(p.dark)
		p.mu.Unlock()
		if dark {
			p.stats.refused.Add(1)
			if tc, ok := c.(*net.TCPConn); ok {
				_ = tc.SetLinger(0)
			}
			_ = c.Close()
			continue
		}
		go p.handle(c)
	}
}

func (p *Link) track(c net.Conn, on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if on {
		p.conns[c] = struct{}{}
	} else {
		delete(p.conns, c)
	}
}

func (p *Proxy) handle(client net.Conn) {
	p.stats.conns.Add(1)
	server, err := net.DialTimeout("tcp", p.upstream, 5*time.Second)
	if err != nil {
		_ = client.Close()
		return
	}
	p.track(client, true)
	p.track(server, true)
	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	closeBoth := func() {
		once.Do(func() {
			cancel()
			_ = client.Close()
			_ = server.Close()
			p.track(client, false)
			p.track(server, false)
		})
	}
	reset := func() {
		p.stats.resets.Add(1)
		if tc, ok := client.(*net.TCPConn); ok {
			_ = tc.SetLinger(0)
		}
		closeBoth()
	}
	if life := p.Profile().MaxConnLife; life > 0 {
		time.AfterFunc(life, reset)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); p.pipe(ctx, client, server, true, reset); closeBoth() }()
	go func() { defer wg.Done(); p.pipe(ctx, server, client, false, reset); closeBoth() }()
	wg.Wait()
}

type chunk struct {
	data []byte
	due  time.Time
}

// pipe copies src→dst applying delay/jitter (order-preserving), loss stalls,
// resets and the shared bandwidth bucket for the direction.
func (p *Proxy) pipe(ctx context.Context, src, dst net.Conn, upstream bool, reset func()) {
	// Small queue + small socket buffers ≈ a radio link's queue (~1 s at 4G
	// rates), so senders see backpressure instead of loopback-sized buffers.
	q := make(chan chunk, 8)
	if tc, ok := src.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(128 << 10)
	}
	go func() {
		defer close(q)
		var last time.Time
		for {
			buf := make([]byte, 16*1024)
			n, err := src.Read(buf)
			if n > 0 {
				pr := p.Profile()
				d := pr.RTT / 2
				if pr.Jitter > 0 {
					d += time.Duration((p.float()*2 - 1) * float64(pr.Jitter))
				}
				due := time.Now().Add(max(d, 0))
				if due.Before(last) {
					due = last // TCP delivers in order
				}
				last = due
				select {
				case q <- chunk{buf[:n], due}:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	var sinceReset float64
	for c := range q {
		if w := time.Until(c.due); w > 0 {
			select {
			case <-time.After(w):
			case <-ctx.Done():
				return
			}
		}
		pr := p.Profile()
		p.mu.Lock()
		b := p.down
		if upstream {
			b = p.up
		}
		p.mu.Unlock()
		if pr.Loss > 0 {
			// Probability at least one of the chunk's ~1448-byte segments was lost;
			// a loss costs roughly one retransmission timeout on a thin mobile link.
			pkts := math.Ceil(float64(len(c.data)) / 1448)
			if p.float() < 1-math.Pow(1-pr.Loss, pkts) {
				p.stats.stalls.Add(1)
				stall := max(200*time.Millisecond, 2*pr.RTT)
				select {
				case <-time.After(stall):
				case <-ctx.Done():
					return
				}
			}
		}
		if err := b.take(ctx, len(c.data)); err != nil {
			return
		}
		if _, err := dst.Write(c.data); err != nil {
			return
		}
		if upstream {
			p.stats.up.Add(int64(len(c.data)))
		} else {
			p.stats.down.Add(int64(len(c.data)))
		}
		if pr.ResetPerMB > 0 {
			sinceReset += float64(len(c.data)) / float64(1<<20)
			// Convert per-MB probability into a per-chunk hazard.
			if p.float() < 1-math.Pow(1-pr.ResetPerMB, float64(len(c.data))/float64(1<<20)) {
				reset()
				return
			}
		}
	}
}

// bucket is a token bucket shared by all connections in one direction.
type bucket struct {
	mu     sync.Mutex
	rate   float64 // bytes per second; 0 = unlimited
	tokens float64
	burst  float64
	last   time.Time
}

func newBucket(kbps int) *bucket {
	r := float64(kbps) * 1000 / 8
	return &bucket{rate: r, burst: math.Max(16*1024, r/20), tokens: 0, last: time.Now()}
}

func (b *bucket) take(ctx context.Context, n int) error {
	if b.rate == 0 {
		return nil
	}
	for {
		b.mu.Lock()
		now := time.Now()
		b.tokens = math.Min(b.burst, b.tokens+now.Sub(b.last).Seconds()*b.rate)
		b.last = now
		if b.tokens >= float64(n) || (b.tokens >= b.burst && float64(n) > b.burst) {
			b.tokens -= float64(n)
			b.mu.Unlock()
			return nil
		}
		need := (float64(n) - b.tokens) / b.rate
		if float64(n) > b.burst {
			need = (b.burst - b.tokens) / b.rate
		}
		b.mu.Unlock()
		select {
		case <-time.After(time.Duration(need * float64(time.Second))):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

var ErrClosed = errors.New("netsim closed")

var _ io.Closer = (*Proxy)(nil)
