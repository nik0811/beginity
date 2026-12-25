package main

import (
	"fmt"

	"github.com/beginity/backend/internal/seed"
)

func main() {
	pool, err := seed.LoadManifest("seed/images/manifest.json")
	if err != nil {
		panic(err)
	}
	accs, err := seed.GenerateAccounts(seed.Options{Count: 100000, RNGSeed: 1, AssignIDs: true, Pool: pool})
	if err != nil {
		panic(err)
	}
	shown := map[string]int{}
	mismatch := 0
	for _, a := range accs {
		meta := pool.AvatarMeta[a.AvatarID]
		if meta.Region != seedRegion(a.Region) || meta.Gender != a.Gender {
			mismatch++
		}
		key := a.Region + "|" + a.Gender
		if shown[key] < 2 {
			fmt.Printf("%s | gender=%s | %s | %s | photo=%s/%s %s\n", a.DisplayName, a.Gender, a.Region, a.Location, meta.Region, meta.Gender, meta.Source)
			shown[key]++
		}
	}
	fmt.Printf("accounts=%d mismatches=%d\n", len(accs), mismatch)
}

func seedRegion(region string) string {
	switch region {
	case "India":
		return "in"
	case "United States":
		return "us"
	case "Europe":
		return "eu"
	case "UAE":
		return "ae"
	case "Russia":
		return "ru"
	}
	return ""
}
