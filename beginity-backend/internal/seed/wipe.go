package seed

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// WipeBatch deletes seed accounts in one roster batch. The founder account is never touched.
func WipeBatch(ctx context.Context, db *pgxpool.Pool, rosterPath string, batch int) (int64, error) {
	rows, err := ReadRoster(rosterPath)
	if err != nil {
		return 0, err
	}
	slice := RosterBatch(rows, batch)
	if len(slice) == 0 {
		return 0, fmt.Errorf("roster has no rows for batch %d", batch)
	}
	emails := make([]string, len(slice))
	for i, r := range slice {
		emails[i] = r.Email
	}
	tag, err := db.Exec(ctx, `
		DELETE FROM users
		WHERE email = ANY($1)
		  AND email LIKE 'seed.%@beginity.invalid'
		  AND NOT EXISTS (
		    SELECT 1 FROM profiles p
		    WHERE p.user_id = users.id AND lower(p.username) = $2
		  )`,
		emails, FounderUsername)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func SeedAccountCount(ctx context.Context, db *pgxpool.Pool) (int, error) {
	var n int
	err := db.QueryRow(ctx, `
		SELECT count(*) FROM users
		WHERE deleted_at IS NULL
		  AND email LIKE 'seed.%@beginity.invalid'`).Scan(&n)
	return n, err
}
