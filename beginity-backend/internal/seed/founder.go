package seed

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func UpdateFounder(ctx context.Context, db *pgxpool.Pool) (uuid.UUID, error) {
	var id uuid.UUID
	var email string
	err := db.QueryRow(ctx, `
		SELECT u.id, u.email
		FROM users u JOIN profiles p ON p.user_id = u.id
		WHERE lower(p.username) = $1 AND u.deleted_at IS NULL`, FounderUsername).Scan(&id, &email)
	if err != nil {
		return uuid.Nil, fmt.Errorf("founder profile %q not found", FounderUsername)
	}
	_, err = db.Exec(ctx, `
		UPDATE profiles SET
		  location_label = 'Pune, India',
		  biography = $2,
		  skills = $3,
		  interests = $4,
		  goals = $5,
		  experience = $6,
		  headline = 'Founder of Beginity',
		  member_type = 'Founder',
		  onboarding_completed_at = COALESCE(onboarding_completed_at, now()),
		  updated_at = now()
		WHERE user_id = $1`,
		id, founderBio(),
		[]string{"Product management", "Software engineering", "Go-to-market", "Hiring", "Community", "Leadership"},
		[]string{"SaaS", "AI", "Mentoring", "Venture capital", "Remote work"},
		[]string{"Share my journey", "Learn from founders", "Collaborate on a project", "Hire talent"},
		founderExperience(),
	)
	if err != nil {
		return uuid.Nil, fmt.Errorf("update founder profile: %w", err)
	}
	_, _ = db.Exec(ctx, `INSERT INTO user_settings (user_id) VALUES ($1) ON CONFLICT DO NOTHING`, id)

	posts := founderPosts()
	now := time.Now().UTC()
	for i, p := range posts {
		var exists bool
		if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM posts WHERE author_id = $1 AND body = $2 AND status = 'published')`, id, p.Body).Scan(&exists); err != nil {
			return uuid.Nil, err
		}
		if exists {
			continue
		}
		topic := p.Topic
		if len(topic) > 40 {
			topic = topic[:40]
		}
		_, err := db.Exec(ctx, `
			INSERT INTO posts (author_id, body, topic, audience, status, created_at)
			VALUES ($1,$2,$3,'public','published',$4)`,
			id, p.Body, topic, now.Add(-time.Duration(len(posts)-i)*time.Hour))
		if err != nil {
			return uuid.Nil, fmt.Errorf("insert founder post: %w", err)
		}
	}
	return id, nil
}

func founderFollowers(ctx context.Context, tx pgx.Tx, founder uuid.UUID, accounts []Account, indexes []int) error {
	rows := make([][]any, 0, len(indexes))
	now := time.Now().UTC()
	for _, i := range indexes {
		if i < 0 || i >= len(accounts) {
			continue
		}
		rows = append(rows, []any{accounts[i].ID, founder, now})
	}
	if len(rows) == 0 {
		return nil
	}
	_, err := tx.CopyFrom(ctx, pgx.Identifier{"follows"}, []string{"follower_id", "followee_id", "created_at"}, pgx.CopyFromRows(rows))
	return err
}
