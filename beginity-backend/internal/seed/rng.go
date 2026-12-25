package seed

import "math/rand/v2"

type rng struct{ r *rand.Rand }

func newRNG(seed uint64) *rng {
	return &rng{r: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))}
}

func (g *rng) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return g.r.IntN(n)
}

func (g *rng) pick(ss []string) string {
	return ss[g.intn(len(ss))]
}

func (g *rng) pickN(ss []string, n int) []string {
	if n > len(ss) {
		n = len(ss)
	}
	idx := g.r.Perm(len(ss))
	out := make([]string, n)
	for i := 0; i < n; i++ {
		out[i] = ss[idx[i]]
	}
	return out
}

func (g *rng) weighted(weights []int) int {
	sum := 0
	for _, w := range weights {
		sum += w
	}
	x := g.intn(sum)
	for i, w := range weights {
		if x < w {
			return i
		}
		x -= w
	}
	return len(weights) - 1
}

func (g *rng) chance(pct int) bool { return g.intn(100) < pct }

func (g *rng) between(lo, hi int) int {
	if hi <= lo {
		return lo
	}
	return lo + g.intn(hi-lo+1)
}
