// Command bench measures what k6 cannot: stream memory, recovery time, false
// budget rejections and two reservation designs. It prints JSON lines.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Pranitshetty12/llm-gateway/internal/ids"
)

var (
	mode    = flag.String("mode", "", "streams, recovery, rejections or designs")
	reps    = flag.Int("reps", 5, "repetitions")
	gateway = flag.String("gateway", "", "gateway URL")
	pid     = flag.Int("gateway-pid", 0, "gateway process id")
	key     = flag.String("key", "", "member key")
	admin   = flag.String("admin", "", "org admin key")
	team    = flag.String("team", "", "team id")
	org     = flag.String("org", "", "org id")
	mock    = flag.String("mock", "", "mock URL")
	version = flag.Bool("version", false, "print the Postgres version")
	client  = &http.Client{Timeout: 120 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 4000}}
)

func main() {
	flag.Parse()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL")+"&pool_max_conns=64")
	check(err)
	defer pool.Close()
	if *version {
		var v string
		check(pool.QueryRow(ctx, `SHOW server_version`).Scan(&v))
		fmt.Print(v)
		return
	}
	for rep := 1; rep <= *reps; rep++ {
		switch *mode {
		case "streams":
			for _, n := range []int{100, 500, 1000} {
				streams(rep, n)
			}
		case "recovery":
			recovery(ctx, pool, rep)
		case "rejections":
			for _, c := range []int{1, 16, 64} {
				rejections(ctx, pool, rep, c)
			}
		case "designs":
			for _, c := range []int{1, 8, 32, 64} {
				for _, d := range []string{"row", "sharded"} {
					throughput(ctx, pool, rep, d, c)
				}
			}
			for _, d := range []string{"row", "sharded"} {
				stranded(ctx, pool, rep, d)
			}
		default:
			log.Fatal("unknown mode")
		}
	}
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func emit(kind string, rep int, v map[string]any) {
	v["kind"], v["rep"] = kind, rep
	raw, _ := json.Marshal(v)
	fmt.Println(string(raw))
}

func call(method, url, k, body string) (int, []byte) {
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	check(err)
	req.Header.Set("Authorization", "Bearer "+k)
	r, err := client.Do(req)
	if err != nil {
		return 0, nil
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	return r.StatusCode, b
}

func control(b string) { call("PUT", *mock+"/control", "", b) }

func pct(x []float64, p float64) float64 {
	if len(x) == 0 {
		return 0
	}
	sort.Float64s(x)
	return x[min(len(x)-1, int(p*float64(len(x))))]
}

func rssKB(pid int) int {
	raw, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	for _, l := range strings.Split(string(raw), "\n") {
		if f := strings.Fields(l); len(f) > 1 && f[0] == "VmRSS:" {
			n, _ := strconv.Atoi(f[1])
			return n
		}
	}
	return 0
}

// streams opens n concurrent five-second streams on one gateway.
func streams(rep, n int) {
	control(`{"mode":"ok","chunks":50,"chunk_ms":100}`)
	time.Sleep(time.Second)
	idle := rssKB(*pid)
	var peak atomic.Int64
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
				peak.Store(max(peak.Load(), int64(rssKB(*pid))))
			}
		}
	}()
	var mu sync.Mutex
	var wg sync.WaitGroup
	var first []float64
	done := 0
	for range n {
		wg.Go(func() {
			start := time.Now()
			req, _ := http.NewRequest("POST", *gateway+"/v1/chat/completions", strings.NewReader(`{"model":"demo-chat","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("Authorization", "Bearer "+*key)
			r, err := client.Do(req)
			if err != nil {
				return
			}
			defer r.Body.Close()
			br := bufio.NewReader(r.Body)
			if _, err = br.ReadString('\n'); err != nil || r.StatusCode != 200 {
				return
			}
			ms := float64(time.Since(start).Microseconds()) / 1000
			rest, _ := io.ReadAll(br)
			mu.Lock()
			defer mu.Unlock()
			first = append(first, ms)
			if strings.HasSuffix(string(rest), "data: [DONE]\n\n") {
				done++
			}
		})
	}
	wg.Wait()
	close(stop)
	emit("streams", rep, map[string]any{"concurrent": n, "completed": done, "first_chunk_p50_ms": pct(first, .5), "first_chunk_p95_ms": pct(first, .95), "idle_rss_kb": idle, "peak_rss_kb": peak.Load()})
	control(`{"mode":"ok","chunks":8,"latency_ms":20}`)
}

// recovery kills a gateway with default timings while 50 requests are open.
func recovery(ctx context.Context, pool *pgxpool.Pool, rep int) {
	control(`{"mode":"ok","chunks":8,"latency_ms":4000}`)
	name := "victim-" + ids.New()[:8]
	cmd := exec.Command("bin/gateway")
	cmd.Env = append(os.Environ(), "GATEWAY_NAME="+name, "LISTEN_ADDR=127.0.0.1:8090")
	check(cmd.Start())
	for range 100 {
		if c, _ := call("GET", "http://127.0.0.1:8090/readyz", "", ""); c == 200 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			call("POST", "http://127.0.0.1:8090/v1/chat/completions", *key, `{"model":"demo-chat","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
		})
	}
	time.Sleep(1500 * time.Millisecond)
	cmd.Process.Kill()
	killed := time.Now()
	cmd.Wait()
	open := func() (n int) {
		check(pool.QueryRow(ctx, `SELECT count(*) FROM attempts a JOIN gateways g ON g.id = a.gateway_id WHERE g.name = $1 AND a.state IN ('RESERVED','SENT')`, name).Scan(&n))
		return n
	}
	before := open()
	for open() > 0 && time.Since(killed) < time.Minute {
		time.Sleep(50 * time.Millisecond)
	}
	sec := time.Since(killed).Seconds()
	wg.Wait()
	emit("recovery", rep, map[string]any{"open_at_kill": before, "recovered_s": sec, "left_open": open()})
	control(`{"mode":"ok","chunks":8,"latency_ms":20}`)
}

// rejections sends 200 requests whose real cost fits the budget exactly. Every
// 402 is a false rejection caused by the conservative reservation.
func rejections(ctx context.Context, pool *pgxpool.Pool, rep, conc int) {
	const n = 200
	body := `{"model":"demo-chat","max_tokens":64,"messages":[{"role":"user","content":"benchmark request"}]}`
	_, raw := call("POST", *gateway+"/admin/orgs/"+*org+"/teams", *admin, `{"name":"`+ids.New()+`"}`)
	var v struct{ ID, Key string }
	check(json.Unmarshal(raw, &v))
	id := v.ID
	call("PUT", *gateway+"/admin/teams/"+id+"/models", *admin, `{"models":["demo-chat"]}`)
	set := func(limit int64) {
		call("PUT", *gateway+"/admin/teams/"+id+"/budget", *admin, fmt.Sprintf(`{"limit_micro":%d}`, limit))
	}
	set(1_000_000)
	_, raw = call("POST", *gateway+"/admin/teams/"+id+"/keys", *admin, "")
	check(json.Unmarshal(raw, &v))
	if c, b := call("POST", *gateway+"/v1/chat/completions", v.Key, body); c != 200 {
		log.Fatal(c, string(b))
	}
	var reserved, actual int64
	check(pool.QueryRow(ctx, `SELECT reserved_micro, charged_micro FROM attempts WHERE team_id = $1`, id).Scan(&reserved, &actual))
	set(actual + actual*n)
	var ok, rejected atomic.Int64
	var wg sync.WaitGroup
	jobs := make(chan int)
	for range conc {
		wg.Go(func() {
			for range jobs {
				if c, _ := call("POST", *gateway+"/v1/chat/completions", v.Key, body); c == 200 {
					ok.Add(1)
				} else if c == 402 {
					rejected.Add(1)
				}
			}
		})
	}
	for i := range n {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	emit("rejections", rep, map[string]any{"concurrency": conc, "requests": n, "ok": ok.Load(), "false_rejections": rejected.Load(), "reserved_micro": reserved, "actual_micro": actual})
}

const shards = 16

// setup creates both designs with the same total budget and the same ledger
// insert, so only the reservation differs.
func setup(ctx context.Context, pool *pgxpool.Pool, total int64) {
	_, err := pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS bench_row (id int PRIMARY KEY, lim bigint, used bigint) WITH (fillfactor = 50);
		CREATE TABLE IF NOT EXISTS bench_shard (id int PRIMARY KEY, lim bigint, used bigint) WITH (fillfactor = 50);
		CREATE TABLE IF NOT EXISTS bench_entry (id bigserial PRIMARY KEY, amount bigint);
		CREATE OR REPLACE FUNCTION bench_take_row(a bigint) RETURNS int LANGUAGE plpgsql AS $$ BEGIN
		  UPDATE bench_row SET used = used + a WHERE id = 0 AND used + a <= lim;
		  IF NOT FOUND THEN RETURN -1; END IF;
		  INSERT INTO bench_entry (amount) VALUES (a); RETURN 0; END $$;
		CREATE OR REPLACE FUNCTION bench_take_shard(a bigint, s int, n int) RETURNS int LANGUAGE plpgsql AS $$ BEGIN
		  FOR i IN 0..n-1 LOOP
		    UPDATE bench_shard SET used = used + a WHERE id = (s + i) % n AND used + a <= lim;
		    IF FOUND THEN INSERT INTO bench_entry (amount) VALUES (a); RETURN (s + i) % n; END IF;
		  END LOOP; RETURN -1; END $$;`)
	check(err)
	_, err = pool.Exec(ctx, `INSERT INTO bench_row VALUES (0, $1, 0) ON CONFLICT (id) DO UPDATE SET lim = $1, used = 0`, total)
	check(err)
	for i := range shards {
		_, err = pool.Exec(ctx, `INSERT INTO bench_shard VALUES ($1, $2, 0) ON CONFLICT (id) DO UPDATE SET lim = $2, used = 0`, i, total/shards)
		check(err)
	}
}

func take(ctx context.Context, pool *pgxpool.Pool, design string, amount int64) (n int) {
	var err error
	if design == "row" {
		err = pool.QueryRow(ctx, `SELECT bench_take_row($1)`, amount).Scan(&n)
	} else {
		err = pool.QueryRow(ctx, `SELECT bench_take_shard($1, $2, $3)`, amount, rand.IntN(shards), shards).Scan(&n)
	}
	check(err)
	return n
}

func throughput(ctx context.Context, pool *pgxpool.Pool, rep int, design string, conc int) {
	setup(ctx, pool, 1<<60)
	var mu sync.Mutex
	var lat []float64
	var wg sync.WaitGroup
	warm := time.Now().Add(time.Second)
	end := warm.Add(5 * time.Second)
	for range conc {
		wg.Go(func() {
			var mine []float64
			for time.Now().Before(end) {
				s := time.Now()
				take(ctx, pool, design, 1)
				if s.After(warm) {
					mine = append(mine, float64(time.Since(s).Microseconds())/1000)
				}
			}
			mu.Lock()
			lat = append(lat, mine...)
			mu.Unlock()
		})
	}
	wg.Wait()
	n := len(lat)
	emit("design_throughput", rep, map[string]any{"design": design, "concurrency": conc, "per_s": float64(n) / 5, "p50_ms": pct(lat, .5), "p95_ms": pct(lat, .95), "p99_ms": pct(lat, .99)})
}

// stranded spends mixed amounts until the first rejection and reports how much
// budget the design could not use, and that neither overspends.
func stranded(ctx context.Context, pool *pgxpool.Pool, rep int, design string) {
	const total = 160_000
	setup(ctx, pool, total)
	var used, firstReject atomic.Int64
	firstReject.Store(-1)
	var wg sync.WaitGroup
	for w := range 16 {
		wg.Go(func() {
			rng := rand.New(rand.NewPCG(uint64(rep), uint64(w)))
			for firstReject.Load() < 0 {
				a := 100 + rng.Int64N(1900)
				if take(ctx, pool, design, a) < 0 {
					firstReject.CompareAndSwap(-1, used.Load())
				} else {
					used.Add(a)
				}
			}
		})
	}
	wg.Wait()
	emit("design_stranded", rep, map[string]any{"design": design, "limit": total, "used_at_first_rejection": firstReject.Load(), "final_used": used.Load(), "overspent": used.Load() > total})
}
