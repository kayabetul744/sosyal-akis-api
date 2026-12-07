// Package domain iş kurallarının dilini tanımlar. HTTP, SQL ve Redis'i bilmez.
package domain

import (
	"context"
	"errors"
	"time"
)

const (
	MaxBodyLength = 500
	DefaultLimit  = 20
	MaxLimit      = 100
)

var (
	ErrNotFound = errors.New("kayıt bulunamadı")
	ErrConflict = errors.New("kayıt zaten var")
	ErrInvalid  = errors.New("geçersiz istek")
)

type User struct {
	ID        int64     `json:"id"`
	Username  string    `json:"username"`
	Followers int       `json:"followers"`
	CreatedAt time.Time `json:"created_at"`
}

type Post struct {
	ID        int64     `json:"id"`
	AuthorID  int64     `json:"author_id"`
	Author    string    `json:"author"`
	Body      string    `json:"body"`
	Likes     int       `json:"likes"`
	CreatedAt time.Time `json:"created_at"`
}

// Page imleçli (keyset) sayfalama sonucudur. NextCursor 0 ise sayfa bitmiştir.
type Page struct {
	Posts      []Post
	NextCursor int64
	Source     Source
}

// Source akışın nereden geldiğini söyler; API bunu X-Cache başlığıyla döner.
type Source string

const (
	SourceHit    Source = "HIT"    // Redis
	SourceMiss   Source = "MISS"   // PostgreSQL, ardından önbellek ısıtıldı
	SourceBypass Source = "BYPASS" // önbellek kullanılmadı
)

// Repository kalıcı veridir: tek doğruluk kaynağı PostgreSQL.
type Repository interface {
	CreateUser(ctx context.Context, username string) (User, error)
	Follow(ctx context.Context, follower, followee int64) (bool, error)
	Unfollow(ctx context.Context, follower, followee int64) (bool, error)
	CreatePost(ctx context.Context, author int64, body string) (Post, error)
	Like(ctx context.Context, user, post int64) (bool, error)
	FollowerCount(ctx context.Context, user int64) (int, error)
	FollowerIDs(ctx context.Context, user int64) ([]int64, error)
	FolloweeIDs(ctx context.Context, user int64) ([]int64, error)
	FeedIDs(ctx context.Context, user, before int64, limit int) ([]int64, error)
	PostsByID(ctx context.Context, ids []int64) (map[int64]Post, error)
}

// FeedCache kaybolabilir veridir: silinirse Repository'den yeniden kurulur.
type FeedCache interface {
	// FeedIDs önbellekteki akışı döner. ok=false ise bu sayfa önbellekten verilemez.
	FeedIDs(ctx context.Context, user, before int64, limit int) (ids []int64, ok bool, err error)
	Warm(ctx context.Context, user int64, postIDs, followees []int64) error
	AddToFeed(ctx context.Context, user int64, postIDs []int64) error
	FanOut(ctx context.Context, followers []int64, postID int64) error
	AddToOutbox(ctx context.Context, author, postID int64) error
	DropFeed(ctx context.Context, user int64) error
	Posts(ctx context.Context, ids []int64) (map[int64]Post, error)
	StorePosts(ctx context.Context, posts map[int64]Post) error
	DropPost(ctx context.Context, id int64) error
}
