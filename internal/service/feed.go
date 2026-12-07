// Package service akışın iş kurallarını içerir.
package service

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/sync/singleflight"

	"github.com/kayabetul744/sosyal-akis-api/internal/domain"
)

type Feed struct {
	repo  domain.Repository
	cache domain.FeedCache
	log   *slog.Logger
	// fanOutLimit: takipçisi bundan çok olan yazarın gönderisi tek tek dağıtılmaz.
	fanOutLimit int
	// cacheSize: bir kullanıcının akışında önbellekte tutulan en çok gönderi.
	cacheSize int
	group     singleflight.Group
}

func NewFeed(repo domain.Repository, cache domain.FeedCache, log *slog.Logger, fanOutLimit, cacheSize int) *Feed {
	return &Feed{repo: repo, cache: cache, log: log, fanOutLimit: fanOutLimit, cacheSize: cacheSize}
}

func (f *Feed) CreateUser(ctx context.Context, username string) (domain.User, error) {
	username = strings.TrimSpace(username)
	if n := utf8.RuneCountInString(username); n < 3 || n > 30 {
		return domain.User{}, fmt.Errorf("%w: kullanıcı adı 3-30 karakter olmalı", domain.ErrInvalid)
	}
	return f.repo.CreateUser(ctx, username)
}

func (f *Feed) Follow(ctx context.Context, follower, followee int64) error {
	if follower == followee {
		return fmt.Errorf("%w: kullanıcı kendini takip edemez", domain.ErrInvalid)
	}
	changed, err := f.repo.Follow(ctx, follower, followee)
	if err != nil || !changed {
		return err
	}
	f.try("akış silinemedi", f.cache.DropFeed(ctx, follower))
	return nil
}

func (f *Feed) Unfollow(ctx context.Context, follower, followee int64) error {
	changed, err := f.repo.Unfollow(ctx, follower, followee)
	if err != nil || !changed {
		return err
	}
	f.try("akış silinemedi", f.cache.DropFeed(ctx, follower))
	return nil
}

// Publish gönderiyi önce PostgreSQL'e yazar, sonra akışlara dağıtır.
// Dağıtım hatası isteği bozmaz: gönderi kayıtlıdır, önbellek süresi dolunca düzelir.
func (f *Feed) Publish(ctx context.Context, author int64, body string) (domain.Post, error) {
	body = strings.TrimSpace(body)
	if n := utf8.RuneCountInString(body); n == 0 || n > domain.MaxBodyLength {
		return domain.Post{}, fmt.Errorf("%w: metin 1-%d karakter olmalı", domain.ErrInvalid, domain.MaxBodyLength)
	}
	post, err := f.repo.CreatePost(ctx, author, body)
	if err != nil {
		return domain.Post{}, err
	}
	f.try("gönderi dağıtılamadı", f.distribute(ctx, post))
	return post, nil
}

func (f *Feed) distribute(ctx context.Context, post domain.Post) error {
	count, err := f.repo.FollowerCount(ctx, post.AuthorID)
	if err != nil {
		return err
	}
	if count > f.fanOutLimit {
		// Çok takipçili yazar: tek yazma. Okuyanlar akışla birleştirir.
		return f.cache.AddToOutbox(ctx, post.AuthorID, post.ID)
	}
	followers, err := f.repo.FollowerIDs(ctx, post.AuthorID)
	if err != nil {
		return err
	}
	return f.cache.FanOut(ctx, followers, post.ID)
}

func (f *Feed) Like(ctx context.Context, user, post int64) error {
	changed, err := f.repo.Like(ctx, user, post)
	if err != nil || !changed {
		return err
	}
	f.try("gönderi önbellekten silinemedi", f.cache.DropPost(ctx, post))
	return nil
}

// Read akışın bir sayfasını döner. Redis yanıt vermezse PostgreSQL'e düşer.
func (f *Feed) Read(ctx context.Context, user, before int64, limit int, bypass bool) (domain.Page, error) {
	if limit <= 0 {
		limit = domain.DefaultLimit
	}
	limit = min(limit, domain.MaxLimit)

	// Sonraki sayfa var mı bilmek için bir fazla kayıt istenir.
	ids, source, err := f.feedIDs(ctx, user, before, limit+1, bypass)
	if err != nil {
		return domain.Page{}, err
	}
	page := domain.Page{Source: source, Posts: []domain.Post{}}
	if len(ids) > limit {
		ids = ids[:limit]
		page.NextCursor = ids[limit-1]
	}
	posts, err := f.hydrate(ctx, ids, bypass)
	if err != nil {
		return domain.Page{}, err
	}
	page.Posts = append(page.Posts, posts...)
	return page, nil
}

func (f *Feed) feedIDs(ctx context.Context, user, before int64, limit int, bypass bool) ([]int64, domain.Source, error) {
	if bypass {
		ids, err := f.repo.FeedIDs(ctx, user, before, limit)
		return ids, domain.SourceBypass, err
	}
	ids, ok, err := f.cache.FeedIDs(ctx, user, before, limit)
	if err != nil {
		f.try("önbellek okunamadı, veritabanına geçiliyor", err)
		ids, err = f.repo.FeedIDs(ctx, user, before, limit)
		return ids, domain.SourceBypass, err
	}
	if ok {
		return ids, domain.SourceHit, nil
	}
	if before == 0 {
		// Aynı akış için aynı anda gelen istekler tek kurulumu paylaşır (cache stampede).
		// İlk isteği yapan bağlantıyı koparırsa bekleyenler etkilenmesin diye iptal taşınmaz.
		_, err, _ = f.group.Do(strconv.FormatInt(user, 10), func() (any, error) {
			return nil, f.warm(context.WithoutCancel(ctx), user)
		})
		f.try("akış ısıtılamadı", err)
	}
	ids, err = f.repo.FeedIDs(ctx, user, before, limit)
	return ids, domain.SourceMiss, err
}

// warm akışı kurar, sonra en yeni gönderileri ikinci kez okur. İlk okuma ile yazma
// arasında yayınlanan bir gönderi "akış henüz yok" diye dağıtılmamış olabilir;
// ikinci okuma bu boşluğu kapatır.
func (f *Feed) warm(ctx context.Context, user int64) error {
	ids, err := f.repo.FeedIDs(ctx, user, 0, f.cacheSize)
	if err != nil {
		return err
	}
	followees, err := f.repo.FolloweeIDs(ctx, user)
	if err != nil {
		return err
	}
	if err := f.cache.Warm(ctx, user, ids, followees); err != nil {
		return err
	}
	latest, err := f.repo.FeedIDs(ctx, user, 0, domain.DefaultLimit)
	if err != nil {
		return err
	}
	return f.cache.AddToFeed(ctx, user, latest)
}

// hydrate kimlikleri gönderilere çevirir: bulunanlar Redis'ten, eksikler tek sorguyla SQL'den.
func (f *Feed) hydrate(ctx context.Context, ids []int64, bypass bool) ([]domain.Post, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	found := map[int64]domain.Post{}
	if !bypass {
		cached, err := f.cache.Posts(ctx, ids)
		f.try("gönderiler önbellekten okunamadı", err)
		if err == nil {
			found = cached
		}
	}
	var missing []int64
	for _, id := range ids {
		if _, ok := found[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		fresh, err := f.repo.PostsByID(ctx, missing)
		if err != nil {
			return nil, err
		}
		if !bypass {
			f.try("gönderiler önbelleğe yazılamadı", f.cache.StorePosts(ctx, fresh))
		}
		for id, p := range fresh {
			found[id] = p
		}
	}
	out := make([]domain.Post, 0, len(ids))
	for _, id := range ids {
		if p, ok := found[id]; ok {
			out = append(out, p)
		}
	}
	return out, nil
}

func (f *Feed) try(msg string, err error) {
	if err != nil {
		f.log.Warn(msg, "hata", err)
	}
}
