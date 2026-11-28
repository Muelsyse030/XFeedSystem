package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type Claims struct {
	UserID   int64  `json:"uid"`
	Username string `json:"username"`
	Role     int8   `json:"role"`
	jwt.RegisteredClaims
}

type sample struct {
	ms int64
	ok bool
}

func loadIDs(path string) []int64 {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []int64
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if v, err := strconv.ParseInt(line, 10, 64); err == nil {
			out = append(out, v)
		}
	}
	return out
}

func main() {
	phasesStr := flag.String("phases", "50,100,200", "")
	sec := flag.Int("sec", 20, "")
	limit := flag.Int("limit", 20, "")
	base := flag.String("base", "http://127.0.0.1:8001", "")
	secretFile := flag.String("secret", "/tmp/jwt_test_secret.txt", "")
	uidsFile := flag.String("uids", "", "")
	flag.Parse()

	uids := loadIDs(*uidsFile)
	if len(uids) == 0 {
		panic("no uids")
	}
	secretRaw, err := os.ReadFile(*secretFile)
	if err != nil {
		panic(err)
	}
	secret := strings.TrimSpace(string(secretRaw))
	tokens := make([]string, len(uids))
	for i, uid := range uids {
		c := Claims{UserID: uid, Username: fmt.Sprintf("u_%d", uid), Role: 0,
			RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(6 * time.Hour)),
				IssuedAt: jwt.NewNumericDate(time.Now()), Issuer: "feed-community"}}
		tk, err := jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString([]byte(secret))
		if err != nil {
			panic(err)
		}
		tokens[i] = tk
	}
	path := fmt.Sprintf("%s/feed?type=following&limit=%d", *base, *limit)
	client := &http.Client{Transport: &http.Transport{MaxIdleConns: 2000, MaxIdleConnsPerHost: 1024, IdleConnTimeout: 90 * time.Second}, Timeout: 30 * time.Second}

	run := func(name string, n int) {
		start := time.Now()
		stop := make(chan struct{})
		var wg sync.WaitGroup
		var mu sync.Mutex
		var samples []sample
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				r := rand.New(rand.NewSource(time.Now().UnixNano() + int64(i)))
				tok := tokens[r.Intn(len(tokens))]
				for {
					select {
					case <-stop:
						return
					default:
					}
					req, _ := http.NewRequest("GET", path, nil)
					req.Header.Set("Authorization", "Bearer "+tok)
					s := time.Now()
					resp, err := client.Do(req)
					ok := false
					if err == nil {
						io.Copy(io.Discard, resp.Body)
						resp.Body.Close()
						ok = resp.StatusCode < 500
					}
					mu.Lock()
					samples = append(samples, sample{ms: time.Since(s).Milliseconds(), ok: ok})
					mu.Unlock()
				}
			}(i)
		}
		time.Sleep(time.Duration(*sec) * time.Second)
		close(stop)
		wg.Wait()
		mu.Lock()
		cur := samples
		mu.Unlock()
		if len(cur) == 0 {
			fmt.Printf("[%s] c=%d req=0\n", name, n)
			return
		}
		durs := make([]int64, len(cur))
		okN := 0
		for i, s := range cur {
			durs[i] = s.ms
			if s.ok {
				okN++
			}
		}
		sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
		p := func(q float64) int64 { return durs[int(float64(len(durs)-1)*q)] }
		qps := float64(len(durs)) / time.Since(start).Seconds()
		fmt.Printf("[%s] c=%d req=%d qps=%.1f err=%d(%.2f%%) p50=%dms p95=%dms p99=%dms max=%dms\n",
			name, n, len(durs), qps, len(durs)-okN, float64(len(durs)-okN)*100/float64(len(durs)), p(0.5), p(0.95), p(0.99), durs[len(durs)-1])
	}
	for _, ps := range strings.Split(*phasesStr, ",") {
		c, _ := strconv.Atoi(strings.TrimSpace(ps))
		run("c"+ps, c)
	}
}
