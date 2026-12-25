package app

// Guards the indexes the busiest reads depend on. PostgreSQL uses a partial index only when
// the query's WHERE provably implies the index's WHERE, so a change to which statuses a
// viewer may see (postVisible) can stop the feed from using its index without failing
// anything: every result stays correct and the query quietly reads the whole posts table
// instead. That is what migration 000015 did, and 000016 repaired. These tests make it fail
// loudly: widen postVisible and the indexes have to be widened with it.
// Enable with BEGINITY_CORE_IT=1.

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPostReadsUseTheirIndexes(t *testing.T) {
	if os.Getenv("BEGINITY_CORE_IT") != "1" {
		t.Skip("set BEGINITY_CORE_IT=1 with PostgreSQL (migrated) running")
	}
	ctx := context.Background()
	db, err := pgxpool.New(ctx, "postgres://beginity_runtime:local-only-runtime-password@127.0.0.1:5432/beginity?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const newest = ` ORDER BY p.created_at DESC, p.id DESC LIMIT 21`
	for _, c := range []struct{ name, query, index string }{
		{"feed", postSelect + ` AND p.audience <> 'group'` + newest, "posts_live_feed_idx"},
		{"one author's posts", postSelect + ` AND p.author_id = $1` + newest, "posts_live_author_idx"},
		{"group posts", postSelect + ` AND p.group_id = $1` + newest, "posts_live_group_idx"},
	} {
		// The test database is nearly empty, where reading the table is always cheapest.
		// With that ruled out the planner takes the index if, and only if, it is allowed to.
		tx, err := db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off; SET LOCAL enable_sort = off`); err != nil {
			t.Fatal(err)
		}
		rows, err := tx.Query(ctx, `EXPLAIN `+c.query, uuid.New())
		if err != nil {
			t.Fatal(err)
		}
		var plan strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			plan.WriteString(line + "\n")
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		_ = tx.Rollback(ctx)
		if !strings.Contains(plan.String(), c.index) {
			t.Errorf("%s no longer reads from %s:\n%s", c.name, c.index, plan.String())
		}
	}
}
