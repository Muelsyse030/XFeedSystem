package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"os"
	"sort"
	"strconv"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"
)

type noteZ struct{ id, millis int64 }

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func main() {
	dsn := flag.String("dsn", "", "")
	raddr := flag.String("redis", "", "")
	threshold := flag.Int64("threshold", 1000000000, "followers>=threshold => celebrity, excluded from user timeline")
	flag.Parse()
	if *dsn == "" {
		*dsn = os.Getenv("XFEED_MYSQL_DSN")
	}
	if *dsn == "" {
		fmt.Fprintln(os.Stderr, "provide -dsn or set XFEED_MYSQL_DSN")
		os.Exit(2)
	}
	if *raddr == "" {
		*raddr = envOr("XFEED_REDIS_ADDR", "127.0.0.1:6380")
	}
	start := time.Now()
	db, err := sql.Open("mysql", *dsn)
	if err != nil {
		panic(err)
	}
	defer db.Close()
	ctx := context.Background()
	rdb := redis.NewClient(&redis.Options{Addr: *raddr, Password: os.Getenv("XFEED_REDIS_PASSWORD")})
	defer rdb.Close()

	rows, err := db.Query("SELECT id, author_id, ROUND(UNIX_TIMESTAMP(published_at)*1000) FROM notes WHERE status=1")
	if err != nil {
		panic(err)
	}
	byAuthor := map[int64][]noteZ{}
	var n int
	for rows.Next() {
		var id, aid, ms int64
		if err := rows.Scan(&id, &aid, &ms); err != nil {
			panic(err)
		}
		byAuthor[aid] = append(byAuthor[aid], noteZ{id, ms})
		n++
	}
	rows.Close()

	rows, err = db.Query("SELECT user_id, follow_id FROM follows")
	if err != nil {
		panic(err)
	}
	follows := map[int64][]int64{}
	for rows.Next() {
		var u, a int64
		if err := rows.Scan(&u, &a); err != nil {
			panic(err)
		}
		follows[u] = append(follows[u], a)
	}
	rows.Close()
	followers := map[int64]int{}
	frows, err := db.Query("SELECT follow_id, COUNT(*) FROM follows GROUP BY follow_id")
	if err != nil {
		panic(err)
	}
	for frows.Next() {
		var aid int64
		var c int
		if err := frows.Scan(&aid, &c); err != nil {
			panic(err)
		}
		followers[aid] = c
	}
	frows.Close()
	celebs := 0
	for _, c := range followers {
		if int64(c) >= *threshold {
			celebs++
		}
	}
	pairs := 0
	for _, v := range follows {
		pairs += len(v)
	}
	fmt.Printf("notes=%d authors=%d follow_users=%d follow_pairs=%d celebs(>=%d)=%d\n", n, len(byAuthor), len(follows), pairs, *threshold, celebs)

	pipe := rdb.Pipeline()
	chunk := 0
	flush := func() {
		if chunk > 0 {
			if _, err := pipe.Exec(ctx); err != nil {
				panic(err)
			}
			pipe = rdb.Pipeline()
			chunk = 0
		}
	}
	zadd := func(key string, id, ms int64) {
		pipe.ZAdd(ctx, key, redis.Z{Score: float64(ms), Member: strconv.FormatInt(id, 10)})
		chunk++
	}
	trim := func(key string, keep int64) {
		pipe.ZRemRangeByRank(ctx, key, 0, -(keep + 1))
		chunk++
	}
	sortZ := func(zs []noteZ) {
		sort.Slice(zs, func(i, j int) bool {
			if zs[i].millis != zs[j].millis {
				return zs[i].millis > zs[j].millis
			}
			return zs[i].id > zs[j].id
		})
	}

	for aid, zs := range byAuthor {
		sortZ(zs)
		key := fmt.Sprintf("feed:author:%d", aid)
		for _, z := range zs {
			zadd(key, z.id, z.millis)
		}
		trim(key, 800)
		if chunk > 4000 {
			flush()
		}
	}
	flush()

	users := make([]int64, 0, len(follows))
	for u := range follows {
		users = append(users, u)
	}
	sort.Slice(users, func(i, j int) bool { return users[i] < users[j] })
	for _, u := range users {
		var cand []noteZ
		seen := map[int64]bool{}
		for _, a := range follows[u] {
			if int64(followers[a]) >= *threshold {
				continue // Celebrity：不 Push，读时从 feed:author 拉取（Pull）
			}
			for _, z := range byAuthor[a] {
				if !seen[z.id] {
					seen[z.id] = true
					cand = append(cand, z)
				}
			}
		}
		if len(cand) == 0 {
			continue
		}
		sortZ(cand)
		if len(cand) > 800 {
			cand = cand[:800]
		}
		key := fmt.Sprintf("feed:following:%d", u)
		for _, z := range cand {
			zadd(key, z.id, z.millis)
		}
		trim(key, 800)
		if chunk > 4000 {
			flush()
		}
	}
	flush()
	fmt.Printf("timelines done (%ds)\n", int(time.Since(start).Seconds()))

	for u, authors := range follows {
		key := fmt.Sprintf("follow:following:%d", u)
		members := make([]interface{}, 0, len(authors))
		for _, a := range authors {
			members = append(members, strconv.FormatInt(a, 10))
		}
		pipe.SAdd(ctx, key, members...)
		pipe.Expire(ctx, key, 2*time.Hour)
		pipe.Set(ctx, fmt.Sprintf("follow:followingflag:%d", u), "1", 2*time.Hour)
		chunk += 3
		if chunk > 4000 {
			flush()
		}
	}
	flush()
	var tlKeys, auKeys int64
	iter := rdb.Scan(ctx, 0, "feed:following:*", 1000).Iterator()
	for iter.Next(ctx) {
		tlKeys++
	}
	iter = rdb.Scan(ctx, 0, "feed:author:*", 1000).Iterator()
	for iter.Next(ctx) {
		auKeys++
	}
	fmt.Printf("done: user_timeline_keys=%d author_keys=%d elapsed=%ds\n", tlKeys, auKeys, int(time.Since(start).Seconds()))
}
