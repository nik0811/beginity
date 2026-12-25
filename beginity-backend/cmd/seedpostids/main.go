package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/beginity/backend/internal/seed"
)

func main() {
	root, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		root = filepath.Join(root, "beginity-backend")
	}
	pool, err := seed.LoadManifest(filepath.Join(root, seed.ManifestRelPath))
	if err != nil {
		panic(err)
	}
	accounts, err := seed.GenerateAccounts(seed.Options{Count: seed.DefaultCount, RNGSeed: seed.DefaultRNGSeed, AssignIDs: true, Pool: pool})
	if err != nil {
		panic(err)
	}
	ids := seed.ExpectedPostIDs(accounts, pool, seed.DefaultRNGSeed)
	out := "/tmp/expected-post-ids.txt"
	f, err := os.Create(out)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	for _, id := range ids {
		fmt.Fprintln(f, id.String())
	}
	fmt.Printf("wrote %d expected post ids to %s\n", len(ids), out)
}
