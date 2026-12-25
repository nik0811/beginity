package main

import (
	"fmt"

	"github.com/beginity/backend/internal/seed"
)

func main() {
	accounts, err := seed.GenerateAccounts(seed.Options{Count: seed.DefaultCount, RNGSeed: seed.DefaultRNGSeed})
	if err != nil {
		panic(err)
	}
	total, min, max := 0, 999, 0
	b2080, b81140, other := 0, 0, 0
	seq := 0
	authorsFull := 0
	for i, a := range accounts {
		total += a.PostCount
		if a.PostCount < min {
			min = a.PostCount
		}
		if a.PostCount > max {
			max = a.PostCount
		}
		switch {
		case a.PostCount >= 20 && a.PostCount <= 80:
			b2080++
		case a.PostCount >= 81 && a.PostCount <= 140:
			b81140++
		default:
			other++
		}
		start := seq + 1
		seq += a.PostCount
		if start <= 615000 && seq >= 615000 {
			fmt.Printf("boundary author index=%d username=%s postCount=%d seq=%d-%d\n", i, a.Username, a.PostCount, start, seq)
		}
		if seq <= 615000 {
			authorsFull++
		}
	}
	fmt.Printf("total_posts=%d min=%d max=%d authors_20_80=%d authors_81_140=%d other=%d authors_fully_seeded_at_615000=%d remaining_authors=%d\n",
		total, min, max, b2080, b81140, other, authorsFull, len(accounts)-authorsFull)
}
