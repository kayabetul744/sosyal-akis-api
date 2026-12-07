// Package postgres domain.Repository arayüzünü PostgreSQL ile uygular.
package postgres

import (
	"context"
	_ "embed"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kayabetul744/sosyal-akis-api/internal/domain"
)

//go:embed schema.sql
var schema string

type Repo struct{ Pool *pgxpool.Pool }

func Open(ctx context.Context, url string) (*Repo, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	if _, err := pool.Exec(ctx, schema); err != nil {
		pool.Close()
		return nil, err
	}
	return &Repo{Pool: pool}, nil
}

func translate(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrNotFound
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case "23505": // unique_violation
			return domain.ErrConflict
		case "23503": // foreign_key_violation
			return domain.ErrNotFound
		}
	}
	return err
}

func (r *Repo) CreateUser(ctx context.Context, username string) (u domain.User, err error) {
	err = r.Pool.QueryRow(ctx,
		`INSERT INTO users (username) VALUES ($1) RETURNING id, username, followers, created_at`, username,
	).Scan(&u.ID, &u.Username, &u.Followers, &u.CreatedAt)
	return u, translate(err)
}

// changeCounted bir satır ekler ya da siler; yalnızca gerçekten değiştiyse sayacı günceller.
// İkisi aynı işlemdedir, bu yüzden sayaç satır sayısından sapmaz.
func (r *Repo) changeCounted(ctx context.Context, change, count string, a, b, target int64) (changed bool, err error) {
	err = pgx.BeginFunc(ctx, r.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, change, a, b)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		changed = true
		_, err = tx.Exec(ctx, count, target)
		return err
	})
	return changed && err == nil, translate(err)
}

func (r *Repo) Follow(ctx context.Context, follower, followee int64) (bool, error) {
	return r.changeCounted(ctx,
		`INSERT INTO follows (follower_id, followee_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		`UPDATE users SET followers = followers + 1 WHERE id = $1`, follower, followee, followee)
}

func (r *Repo) Unfollow(ctx context.Context, follower, followee int64) (bool, error) {
	return r.changeCounted(ctx,
		`DELETE FROM follows WHERE follower_id = $1 AND followee_id = $2`,
		`UPDATE users SET followers = followers - 1 WHERE id = $1`, follower, followee, followee)
}

func (r *Repo) Like(ctx context.Context, user, post int64) (bool, error) {
	return r.changeCounted(ctx,
		`INSERT INTO likes (user_id, post_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		`UPDATE posts SET likes = likes + 1 WHERE id = $1`, user, post, post)
}

func (r *Repo) CreatePost(ctx context.Context, author int64, body string) (p domain.Post, err error) {
	err = r.Pool.QueryRow(ctx, `
		WITH yeni AS (
			INSERT INTO posts (author_id, body) VALUES ($1, $2)
			RETURNING id, author_id, body, likes, created_at
		)
		SELECT y.id, y.author_id, u.username, y.body, y.likes, y.created_at
		FROM yeni y JOIN users u ON u.id = y.author_id`, author, body,
	).Scan(&p.ID, &p.AuthorID, &p.Author, &p.Body, &p.Likes, &p.CreatedAt)
	return p, translate(err)
}

func (r *Repo) FollowerCount(ctx context.Context, user int64) (n int, err error) {
	err = r.Pool.QueryRow(ctx, `SELECT followers FROM users WHERE id = $1`, user).Scan(&n)
	return n, translate(err)
}

func (r *Repo) ids(ctx context.Context, sql string, args ...any) ([]int64, error) {
	rows, err := r.Pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

func (r *Repo) FollowerIDs(ctx context.Context, user int64) ([]int64, error) {
	return r.ids(ctx, `SELECT follower_id FROM follows WHERE followee_id = $1`, user)
}

func (r *Repo) FolloweeIDs(ctx context.Context, user int64) ([]int64, error) {
	return r.ids(ctx, `SELECT followee_id FROM follows WHERE follower_id = $1`, user)
}

// FeedIDs her takip edilen yazardan en çok limit kadar kimlik alır (LATERAL), sonra birleştirir.
// Böylece posts_author_idx üzerinde yalnızca gereken satırlar okunur.
func (r *Repo) FeedIDs(ctx context.Context, user, before int64, limit int) ([]int64, error) {
	return r.ids(ctx, `
		SELECT p.id
		FROM follows f
		CROSS JOIN LATERAL (
			SELECT id FROM posts
			WHERE author_id = f.followee_id AND ($2::bigint = 0 OR id < $2)
			ORDER BY id DESC
			LIMIT $3
		) p
		WHERE f.follower_id = $1
		ORDER BY p.id DESC
		LIMIT $3`, user, before, limit)
}

func (r *Repo) PostsByID(ctx context.Context, ids []int64) (map[int64]domain.Post, error) {
	rows, err := r.Pool.Query(ctx, `
		SELECT p.id, p.author_id, u.username, p.body, p.likes, p.created_at
		FROM posts p JOIN users u ON u.id = p.author_id
		WHERE p.id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	posts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[domain.Post])
	if err != nil {
		return nil, err
	}
	out := make(map[int64]domain.Post, len(posts))
	for _, p := range posts {
		out[p.ID] = p
	}
	return out, nil
}
