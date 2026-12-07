package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/kayabetul744/sosyal-akis-api/internal/domain"
	"github.com/kayabetul744/sosyal-akis-api/internal/httpapi"
	"github.com/kayabetul744/sosyal-akis-api/internal/postgres"
	"github.com/kayabetul744/sosyal-akis-api/internal/rediscache"
	"github.com/kayabetul744/sosyal-akis-api/internal/service"
)

// Testler gerçek PostgreSQL ve Redis üzerinde, HTTP katmanından geçerek çalışır.
// Küçük sınırlar (dağıtım 3, önbellek 10) kenar durumları az veriyle tetikler.
type env struct {
	t    *testing.T
	url  string
	rdb  *redis.Client
	repo *postgres.Repo
}

func setup(t *testing.T, redisAddr string) *env {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL yok: docker compose run --rm test")
	}
	ctx := context.Background()
	repo, err := postgres.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(repo.Pool.Close)
	if _, err := repo.Pool.Exec(ctx, `TRUNCATE users, follows, posts, likes RESTART IDENTITY CASCADE`); err != nil {
		t.Fatal(err)
	}
	if redisAddr == "" {
		redisAddr = os.Getenv("TEST_REDIS_ADDR")
	}
	rdb := redis.NewClient(&redis.Options{Addr: redisAddr, DB: 1, DialTimeout: 200 * time.Millisecond, MaxRetries: -1})
	t.Cleanup(func() { rdb.Close() })
	rdb.FlushDB(ctx)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	feed := service.NewFeed(repo, rediscache.New(rdb, 10, time.Minute), log, 3, 10)
	srv := httptest.NewServer(httpapi.New(feed, repo.Pool.Ping, log, false))
	t.Cleanup(srv.Close)
	return &env{t, srv.URL, rdb, repo}
}

func (e *env) call(method, path string, user int64, body string, want int, out any) http.Header {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.url+path, strings.NewReader(body))
	if user > 0 {
		req.Header.Set("X-User-ID", fmt.Sprint(user))
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	if res.StatusCode != want {
		e.t.Fatalf("%s %s: durum %d, beklenen %d: %s", method, path, res.StatusCode, want, raw)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			e.t.Fatal(err)
		}
	}
	return res.Header
}

func (e *env) user(name string) int64 {
	e.t.Helper()
	var u domain.User
	e.call("POST", "/v1/users", 0, fmt.Sprintf(`{"username":%q}`, name), 201, &u)
	return u.ID
}

func (e *env) follow(a, b int64) {
	e.t.Helper()
	e.call("PUT", fmt.Sprintf("/v1/following/%d", b), a, "", 204, nil)
}

func (e *env) post(user int64, body string) int64 {
	e.t.Helper()
	var p domain.Post
	e.call("POST", "/v1/posts", user, fmt.Sprintf(`{"body":%q}`, body), 201, &p)
	return p.ID
}

type page struct {
	Data []domain.Post `json:"data"`
	Next *string       `json:"next_cursor"`
}

func (e *env) feed(user int64, query, wantCache string) page {
	e.t.Helper()
	var p page
	h := e.call("GET", "/v1/feed"+query, user, "", 200, &p)
	if got := h.Get("X-Cache"); wantCache != "" && got != wantCache {
		e.t.Fatalf("X-Cache %s, beklenen %s", got, wantCache)
	}
	return p
}

func bodies(p page) string {
	var out []string
	for _, x := range p.Data {
		out = append(out, x.Body)
	}
	return strings.Join(out, ",")
}

func TestFirstReadWarmsThenFanOutUpdatesCache(t *testing.T) {
	e := setup(t, "")
	ada, can := e.user("ada"), e.user("can")
	e.follow(ada, can)
	e.post(can, "bir")

	if got := bodies(e.feed(ada, "", "MISS")); got != "bir" {
		t.Fatalf("ilk okuma: %q", got)
	}
	e.post(can, "iki")
	if got := bodies(e.feed(ada, "", "HIT")); got != "iki,bir" {
		t.Fatalf("dağıtım sonrası: %q", got)
	}
}

func TestEmptyFeedIsCached(t *testing.T) {
	e := setup(t, "")
	ada := e.user("ada")
	e.feed(ada, "", "MISS")
	if p := e.feed(ada, "", "HIT"); len(p.Data) != 0 {
		t.Fatal("boş akış bekleniyordu")
	}
}

func TestBigAuthorIsMergedOnRead(t *testing.T) {
	e := setup(t, "")
	star, can := e.user("star"), e.user("can")
	var reader int64
	for i := range 4 { // sınır 3: dördüncü takipçiyle dağıtım durur
		reader = e.user(fmt.Sprintf("takipci%d", i))
		e.follow(reader, star)
	}
	e.follow(reader, can)
	e.feed(reader, "", "MISS")
	first := e.post(star, "yıldız")
	e.post(can, "can")

	if n := e.rdb.ZScore(context.Background(), fmt.Sprintf("feed:%d", reader), fmt.Sprint(first)); n.Err() == nil {
		t.Fatal("çok takipçili yazarın gönderisi akışa kopyalanmamalıydı")
	}
	if got := bodies(e.feed(reader, "", "HIT")); got != "can,yıldız" {
		t.Fatalf("birleştirme: %q", got)
	}
}

func TestCursorWalksPastCacheWithoutGapsOrRepeats(t *testing.T) {
	e := setup(t, "")
	ada, can := e.user("ada"), e.user("can")
	e.follow(ada, can)
	const total = 25 // önbellek 10 gönderi tutar, gerisi veritabanından gelir
	for i := range total {
		e.post(can, fmt.Sprint(i))
	}
	e.feed(ada, "", "MISS")
	seen, query, sources := map[int64]bool{}, "?limit=4", map[string]int{}
	for {
		var p page
		h := e.call("GET", "/v1/feed"+query, ada, "", 200, &p)
		sources[h.Get("X-Cache")]++
		for _, x := range p.Data {
			if seen[x.ID] {
				t.Fatalf("gönderi %d iki kez geldi", x.ID)
			}
			seen[x.ID] = true
		}
		if p.Next == nil {
			break
		}
		query = "?limit=4&cursor=" + *p.Next
	}
	if len(seen) != total {
		t.Fatalf("%d gönderi geldi, beklenen %d", len(seen), total)
	}
	if sources["HIT"] == 0 || sources["MISS"] == 0 {
		t.Fatalf("iki kaynak da kullanılmalıydı: %v", sources)
	}
}

func TestUnfollowRemovesPosts(t *testing.T) {
	e := setup(t, "")
	ada, can := e.user("ada"), e.user("can")
	e.follow(ada, can)
	e.post(can, "bir")
	e.feed(ada, "", "MISS")
	e.call("DELETE", fmt.Sprintf("/v1/following/%d", can), ada, "", 204, nil)
	if p := e.feed(ada, "", "MISS"); len(p.Data) != 0 {
		t.Fatalf("takip bırakılınca akış boşalmalıydı: %q", bodies(p))
	}
}

func TestConcurrentLikesCountOncePerUser(t *testing.T) {
	e := setup(t, "")
	ada, can := e.user("ada"), e.user("can")
	e.follow(ada, can)
	id := e.post(can, "bir")
	e.feed(ada, "", "MISS")
	users := []int64{ada, can}
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest("PUT", fmt.Sprintf("%s/v1/posts/%d/like", e.url, id), nil)
			req.Header.Set("X-User-ID", fmt.Sprint(users[i%2]))
			if res, err := http.DefaultClient.Do(req); err == nil {
				res.Body.Close()
			}
		}()
	}
	wg.Wait()
	if likes := e.feed(ada, "", "HIT").Data[0].Likes; likes != 2 {
		t.Fatalf("beğeni %d, beklenen 2", likes)
	}
}

func TestRedisDownFallsBackToPostgres(t *testing.T) {
	e := setup(t, "127.0.0.1:1") // dinleyen yok
	ada, can := e.user("ada"), e.user("can")
	e.follow(ada, can)
	e.post(can, "bir")
	if got := bodies(e.feed(ada, "", "BYPASS")); got != "bir" {
		t.Fatalf("Redis yokken: %q", got)
	}
}

func TestErrors(t *testing.T) {
	e := setup(t, "")
	ada := e.user("ada")
	for _, c := range []struct {
		name, method, path, body string
		user                     int64
		want                     int
	}{
		{"kimliksiz", "GET", "/v1/feed", "", 0, 401},
		{"bozuk json", "POST", "/v1/posts", "{", ada, 400},
		{"bilinmeyen alan", "POST", "/v1/posts", `{"body":"a","admin":true}`, ada, 400},
		{"boş metin", "POST", "/v1/posts", `{"body":"  "}`, ada, 422},
		{"uzun metin", "POST", "/v1/posts", `{"body":"` + strings.Repeat("ş", 501) + `"}`, ada, 422},
		{"aynı ad", "POST", "/v1/users", `{"username":"ada"}`, 0, 409},
		{"kendini takip", "PUT", fmt.Sprintf("/v1/following/%d", ada), "", ada, 422},
		{"olmayan kişi", "PUT", "/v1/following/999", "", ada, 404},
		{"olmayan gönderi", "PUT", "/v1/posts/999/like", "", ada, 404},
		{"eksi limit", "GET", "/v1/feed?limit=-1", "", ada, 422},
	} {
		t.Run(c.name, func(t *testing.T) {
			e.t = t
			e.call(c.method, c.path, c.user, c.body, c.want, nil)
		})
	}
	e.t = t
	e.post(ada, strings.Repeat("ş", 500)) // sınır karakter sayar, bayt değil
}
