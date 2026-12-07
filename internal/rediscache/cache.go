// Package rediscache domain.FeedCache arayüzünü Redis ile uygular.
//
// Anahtarlar:
//
//	feed:{kullanıcı}    ZSET  akıştaki gönderi kimlikleri (puan = kimlik)
//	follows:{kullanıcı} SET   takip edilen yazarlar
//	outbox:{yazar}      ZSET  çok takipçili yazarın son gönderileri
//	big-authors         SET   outbox kullanan yazarlar
//	post:{kimlik}       JSON  gönderi içeriği
package rediscache

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/kayabetul744/sosyal-akis-api/internal/domain"
)

const bigAuthors = "big-authors"

type Cache struct {
	rdb  *redis.Client
	size int
	ttl  time.Duration
}

func New(rdb *redis.Client, size int, ttl time.Duration) *Cache {
	return &Cache{rdb: rdb, size: size, ttl: ttl}
}

func key(prefix string, id int64) string { return prefix + ":" + strconv.FormatInt(id, 10) }

// addIfExists yalnızca ısınmış akışlara yazar. Kontrol ve yazma tek adımda olmalı:
// arada süresi dolan bir akış tek gönderiyle yeniden doğarsa eksik akış "tam" sanılır.
var addIfExists = redis.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 0 then return 0 end
for i = 2, #ARGV do redis.call('ZADD', KEYS[1], ARGV[i], ARGV[i]) end
redis.call('ZREMRANGEBYRANK', KEYS[1], 1, -(tonumber(ARGV[1]) + 1))
return 1`)

func (c *Cache) FeedIDs(ctx context.Context, user, before int64, limit int) ([]int64, bool, error) {
	upper := "+inf"
	if before > 0 {
		upper = "(" + strconv.FormatInt(before, 10)
	}
	byScore := &redis.ZRangeBy{Max: upper, Min: "(0", Count: int64(limit)}

	pipe := c.rdb.Pipeline()
	card := pipe.ZCard(ctx, key("feed", user))
	own := pipe.ZRevRangeByScore(ctx, key("feed", user), byScore)
	big := pipe.SInter(ctx, key("follows", user), bigAuthors)
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, false, err
	}
	// 0 üyeli nöbetçi kayıt sayesinde boş akış ile hiç kurulmamış akış ayrılır.
	if card.Val() == 0 {
		return nil, false, nil
	}
	// Akış kırpılmışsa ve sayfa dolmuyorsa devamı yalnızca veritabanında vardır.
	if len(own.Val()) < limit && card.Val() > int64(c.size) {
		return nil, false, nil
	}

	members := own.Val()
	if authors := big.Val(); len(authors) > 0 {
		pipe := c.rdb.Pipeline()
		cmds := make([]*redis.StringSliceCmd, len(authors))
		for i, a := range authors {
			cmds[i] = pipe.ZRevRangeByScore(ctx, "outbox:"+a, byScore)
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return nil, false, err
		}
		for _, cmd := range cmds {
			members = append(members, cmd.Val()...)
		}
	}
	return newest(members, limit), true, nil
}

// newest kimlikleri yeniden eskiye sıralar, tekrarları atar ve limit kadarını döner.
func newest(members []string, limit int) []int64 {
	ids := make([]int64, 0, len(members))
	for _, m := range members {
		if id, err := strconv.ParseInt(m, 10, 64); err == nil {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b int64) int { return int(min(1, max(-1, b-a))) })
	ids = slices.Compact(ids)
	return ids[:min(limit, len(ids))]
}

func (c *Cache) Warm(ctx context.Context, user int64, postIDs, followees []int64) error {
	feed, follows := key("feed", user), key("follows", user)
	members := []redis.Z{{Score: 0, Member: 0}}
	for _, id := range postIDs {
		members = append(members, redis.Z{Score: float64(id), Member: id})
	}
	_, err := c.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.Del(ctx, feed, follows)
		p.ZAdd(ctx, feed, members...)
		p.Expire(ctx, feed, c.ttl)
		if len(followees) > 0 {
			p.SAdd(ctx, follows, anys(followees)...)
			// Akıştan önce dolarsa büyük yazarlar akıştan düşer; bu yüzden biraz uzun yaşar.
			p.Expire(ctx, follows, c.ttl+time.Minute)
		}
		return nil
	})
	return err
}

func (c *Cache) AddToFeed(ctx context.Context, user int64, postIDs []int64) error {
	if len(postIDs) == 0 {
		return nil
	}
	args := append([]any{c.size}, anys(postIDs)...)
	return addIfExists.Run(ctx, c.rdb, []string{key("feed", user)}, args...).Err()
}

func (c *Cache) FanOut(ctx context.Context, followers []int64, postID int64) error {
	if len(followers) == 0 {
		return nil
	}
	if err := addIfExists.Load(ctx, c.rdb).Err(); err != nil {
		return err
	}
	for batch := range slices.Chunk(followers, 500) {
		_, err := c.rdb.Pipelined(ctx, func(p redis.Pipeliner) error {
			for _, f := range batch {
				addIfExists.EvalSha(ctx, p, []string{key("feed", f)}, c.size, postID)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *Cache) AddToOutbox(ctx context.Context, author, postID int64) error {
	outbox := key("outbox", author)
	_, err := c.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.ZAdd(ctx, outbox, redis.Z{Score: float64(postID), Member: postID})
		p.ZRemRangeByRank(ctx, outbox, 0, int64(-c.size-1))
		p.Expire(ctx, outbox, 2*c.ttl)
		p.SAdd(ctx, bigAuthors, author)
		return nil
	})
	return err
}

func (c *Cache) DropFeed(ctx context.Context, user int64) error {
	return c.rdb.Del(ctx, key("feed", user), key("follows", user)).Err()
}

func (c *Cache) Posts(ctx context.Context, ids []int64) (map[int64]domain.Post, error) {
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = key("post", id)
	}
	values, err := c.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	out := make(map[int64]domain.Post, len(ids))
	for _, v := range values {
		s, ok := v.(string)
		if !ok {
			continue
		}
		var p domain.Post
		if json.Unmarshal([]byte(s), &p) == nil {
			out[p.ID] = p
		}
	}
	return out, nil
}

func (c *Cache) StorePosts(ctx context.Context, posts map[int64]domain.Post) error {
	if len(posts) == 0 {
		return nil
	}
	_, err := c.rdb.Pipelined(ctx, func(p redis.Pipeliner) error {
		for id, post := range posts {
			raw, err := json.Marshal(post)
			if err != nil {
				return err
			}
			p.Set(ctx, key("post", id), raw, c.ttl)
		}
		return nil
	})
	return err
}

func (c *Cache) DropPost(ctx context.Context, id int64) error {
	return c.rdb.Del(ctx, key("post", id)).Err()
}

func anys(ids []int64) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}
