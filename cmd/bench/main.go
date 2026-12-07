// bench örnek veri yükler ve aynı akışı önbellekli ve önbelleksiz okuyup süreleri karşılaştırır.
package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	users, follows, posts = 5_000, 100, 500_000
	requests, workers     = 20_000, 50
	activeUsers           = 1_000
)

func main() {
	ctx := context.Background()
	seed(ctx)
	api := os.Getenv("API_URL")
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: workers}}

	measure(client, api, "", activeUsers) // ısıtma, ölçüme girmez
	fmt.Printf("%d kullanıcı, %d takip, %d gönderi | %d istek, %d eşzamanlı istemci, sayfa 20\n\n",
		users, users*follows, posts, requests, workers)
	fmt.Println("| Okuma yolu | istek/sn | p50 | p95 | p99 |")
	fmt.Println("|---|---:|---:|---:|---:|")
	for _, c := range []struct{ name, query string }{
		{"PostgreSQL (önbelleksiz)", "&cache=off"},
		{"Redis (ısınmış akış)", ""},
	} {
		d, total := measure(client, api, c.query, requests)
		at := func(p float64) string {
			return fmt.Sprintf("%.1f ms", float64(d[int(p*float64(len(d)-1))].Microseconds())/1000)
		}
		fmt.Printf("| %s | %.0f | %s | %s | %s |\n", c.name, float64(len(d))/total.Seconds(), at(.5), at(.95), at(.99))
	}
}

func seed(ctx context.Context) {
	db, err := pgx.Connect(ctx, os.Getenv("DATABASE_URL"))
	check(err)
	defer db.Close(ctx)
	for _, q := range []string{
		`TRUNCATE users, follows, posts, likes RESTART IDENTITY CASCADE`,
		fmt.Sprintf(`INSERT INTO users (username) SELECT 'kullanici' || g FROM generate_series(1, %d) g`, users),
		fmt.Sprintf(`INSERT INTO follows (follower_id, followee_id)
			SELECT u, 1 + (u + g * 37) %% %d FROM generate_series(1, %d) u, generate_series(1, %d) g
			WHERE u <> 1 + (u + g * 37) %% %d ON CONFLICT DO NOTHING`, users, users, follows, users),
		`UPDATE users u SET followers = (SELECT count(*) FROM follows f WHERE f.followee_id = u.id)`,
		fmt.Sprintf(`INSERT INTO posts (author_id, body)
			SELECT 1 + floor(random() * %d)::int, 'Örnek gönderi ' || g FROM generate_series(1, %d) g`, users, posts),
		`VACUUM ANALYZE`,
	} {
		_, err := db.Exec(ctx, q)
		check(err)
	}
}

func measure(client *http.Client, api, query string, n int) ([]time.Duration, time.Duration) {
	jobs, results := make(chan int, n), make([]time.Duration, n)
	for i := range n {
		jobs <- i
	}
	close(jobs)
	start := time.Now()
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				user := 1 + rand.IntN(activeUsers)
				if n == activeUsers {
					user = 1 + i
				}
				req, _ := http.NewRequest("GET", api+"/v1/feed?limit=20"+query, nil)
				req.Header.Set("X-User-ID", fmt.Sprint(user))
				t := time.Now()
				res, err := client.Do(req)
				check(err)
				_, _ = io.Copy(io.Discard, res.Body)
				res.Body.Close()
				results[i] = time.Since(t)
				if res.StatusCode != http.StatusOK {
					log.Fatalf("durum %d", res.StatusCode)
				}
			}
		}()
	}
	wg.Wait()
	total := time.Since(start)
	slices.Sort(results)
	return results, total
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
