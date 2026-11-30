// Package tests runs the real binaries against real Postgres and Redis.
package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Pranitshetty12/budget-safe-llm-gateway/internal/ids"
	"github.com/Pranitshetty12/budget-safe-llm-gateway/internal/ledger"
	"github.com/Pranitshetty12/budget-safe-llm-gateway/internal/seed"
	"github.com/Pranitshetty12/budget-safe-llm-gateway/internal/store"
)

var binDir string

func TestMain(m *testing.M) {
	if os.Getenv("TEST_DATABASE_URL") == "" || os.Getenv("TEST_REDIS_URL") == "" {
		fmt.Println("TEST_DATABASE_URL and TEST_REDIS_URL are not set")
		if os.Getenv("CI") != "" {
			os.Exit(1) // never skip silently in CI
		}
		os.Exit(0)
	}
	var err error
	if binDir, err = os.MkdirTemp("", "bsg"); err != nil {
		panic(err)
	}
	cmd := exec.Command("go", "build", "-tags", "failpoint", "-o", binDir+string(filepath.Separator), "../cmd/...")
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Println(string(out))
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(binDir)
	os.Exit(code)
}

func bin(name string) string {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(binDir, name)
}

// env is an isolated database with two mock providers.
type env struct {
	t            *testing.T
	pool         *pgxpool.Pool
	dbURL        string
	mockA, mockB string
	keys         seed.Keys
	client       *http.Client
	noVerify     bool
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	base := os.Getenv("TEST_DATABASE_URL")
	admin, err := pgx.Connect(ctx, base)
	must(t, err)
	name := "t_" + strings.ReplaceAll(ids.New(), "-", "")
	_, err = admin.Exec(ctx, "CREATE DATABASE "+name)
	must(t, err)
	u, _ := url.Parse(base)
	u.Path = "/" + name
	e := &env{t: t, dbURL: u.String(), client: &http.Client{Timeout: 90 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 2000}}}
	e.pool, err = store.Open(ctx, e.dbURL, 4)
	must(t, err)
	t.Cleanup(func() {
		e.pool.Close()
		admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
		admin.Close(ctx)
	})
	must(t, store.Migrate(ctx, e.pool))
	e.mockA, e.mockB = e.startMock(), e.startMock()
	must(t, seed.Demo(ctx, e.pool, e.mockA+"/v1", e.mockB+"/v1"))
	e.keys, err = seed.Issue(ctx, e.pool)
	must(t, err)
	t.Cleanup(func() {
		if !e.noVerify {
			e.verify()
		}
	})
	return e
}

// verify fails the test on any ledger violation.
func (e *env) verify() {
	e.t.Helper()
	bad, err := ledger.Verify(context.Background(), e.pool)
	if err != nil {
		e.t.Errorf("verify: %v", err)
	}
	for _, b := range bad {
		e.t.Errorf("LEDGER VIOLATION %s", b)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func freePort(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer l.Close()
	return l.Addr().String()
}

// proc is a child process that can be killed without warning.
type proc struct {
	cmd  *exec.Cmd
	url  string
	log  *bytes.Buffer
	done chan struct{}
}

func (p *proc) kill() { p.cmd.Process.Kill(); <-p.done }

func (p *proc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (e *env) start(name, addr, ready string, vars ...string) *proc {
	e.t.Helper()
	p := &proc{cmd: exec.Command(bin(name)), url: "http://" + addr, log: &bytes.Buffer{}, done: make(chan struct{})}
	p.cmd.Env = append(os.Environ(), append([]string{"LISTEN_ADDR=" + addr}, vars...)...)
	p.cmd.Stdout, p.cmd.Stderr = p.log, p.log
	must(e.t, p.cmd.Start())
	go func() { p.cmd.Wait(); close(p.done) }()
	e.t.Cleanup(func() {
		p.kill()
		if e.t.Failed() {
			s := p.log.String()
			e.t.Logf("--- %s log tail\n%s", name, s[max(0, len(s)-3000):])
		}
	})
	e.eventually(20*time.Second, name+" ready", func() bool {
		r, err := e.client.Get(p.url + ready)
		if err != nil {
			return false
		}
		r.Body.Close()
		return r.StatusCode == 200
	})
	return p
}

func (e *env) startMock() string { return e.start("mock", freePort(e.t), "/healthz").url }

func (e *env) gateway(name string, vars ...string) *proc {
	e.t.Helper()
	return e.start("gateway", freePort(e.t), "/readyz", append([]string{"GATEWAY_NAME=" + name, "DATABASE_URL=" + e.dbURL,
		"REDIS_URL=" + os.Getenv("TEST_REDIS_URL"), "ALLOW_PRIVATE_PROVIDER_HOSTS=127.0.0.1", "HEARTBEAT=200ms", "DEAD_AFTER=1500ms"}, vars...)...)
}

func (e *env) eventually(d time.Duration, what string, f func() bool) {
	e.t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if f() {
			return
		}
	}
	e.t.Fatalf("timed out waiting for: %s", what)
}

type resp struct {
	status int
	body   string
	header http.Header
}

func (r resp) code() string {
	var v struct {
		Error struct{ Code string }
	}
	json.Unmarshal([]byte(r.body), &v)
	return v.Error.Code
}

func (e *env) do(method, u, key, body string, hdr ...string) (resp, error) {
	req, err := http.NewRequest(method, u, strings.NewReader(body))
	if err != nil {
		return resp{}, err
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for i := 0; i < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	r, err := e.client.Do(req)
	if err != nil {
		return resp{}, err
	}
	defer r.Body.Close()
	raw, err := io.ReadAll(r.Body)
	return resp{r.StatusCode, string(raw), r.Header}, err
}

// want performs a request and checks its status and error code.
func (e *env) want(status int, code, method, u, key, body string, hdr ...string) resp {
	e.t.Helper()
	r, err := e.do(method, u, key, body, hdr...)
	must(e.t, err)
	if r.status != status || r.code() != code {
		e.t.Fatalf("%s %s: want %d %q, got %d %s", method, u, status, code, r.status, r.body)
	}
	return r
}

const chatBody = `{"model":"demo-chat","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`
const streamBody = `{"model":"demo-chat","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`

func (e *env) control(mock, behavior string) {
	e.t.Helper()
	e.want(200, "", "PUT", mock+"/control", "", behavior)
}

type mockStats struct {
	Inflight  int   `json:"inflight"`
	Calls     int   `json:"calls"`
	Canceled  int   `json:"canceled"`
	Bytes     int64 `json:"bytes_written"`
	Dups      int   `json:"duplicate_attempts"`
	AuthSeen  bool  `json:"auth_seen"`
	BilledIn  int64 `json:"billed_in"`
	BilledOut int64 `json:"billed_out"`
}

func (e *env) stats(mock string) (s mockStats) {
	e.t.Helper()
	r := e.want(200, "", "GET", mock+"/stats", "", "")
	must(e.t, json.Unmarshal([]byte(r.body), &s))
	return s
}

func (e *env) balance(team string) ledger.Balance {
	e.t.Helper()
	b, err := (&ledger.Ledger{Pool: e.pool}).Balance(context.Background(), team)
	must(e.t, err)
	return b
}

// count runs a scalar query.
func (e *env) count(sql string, args ...any) (n int64) {
	e.t.Helper()
	must(e.t, e.pool.QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	_, err := e.pool.Exec(context.Background(), sql, args...)
	must(e.t, err)
}

func (e *env) states(team string) map[string]int {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT state, count(*)::int FROM attempts WHERE team_id = $1 GROUP BY 1`, team)
	must(e.t, err)
	out := map[string]int{}
	var s string
	var n int
	_, err = pgx.ForEachRow(rows, []any{&s, &n}, func() error { out[s] = n; return nil })
	must(e.t, err)
	return out
}

// team creates an unlimited-rate team with a budget and returns its id and key.
func (e *env) team(gw string, budget int64) (id, key string) {
	e.t.Helper()
	r := e.want(200, "", "POST", gw+"/admin/orgs/"+e.keys.OrgID+"/teams", e.keys.OrgAdmin, `{"name":"`+ids.New()+`"}`)
	var v struct{ ID, Key string }
	must(e.t, json.Unmarshal([]byte(r.body), &v))
	id = v.ID
	e.want(200, "", "PUT", gw+"/admin/teams/"+id+"/models", e.keys.OrgAdmin, `{"models":["demo-chat"]}`)
	e.want(200, "", "PUT", gw+"/admin/teams/"+id+"/budget", e.keys.OrgAdmin, fmt.Sprintf(`{"limit_micro":%d}`, budget))
	r = e.want(200, "", "POST", gw+"/admin/teams/"+id+"/keys", e.keys.OrgAdmin, "")
	must(e.t, json.Unmarshal([]byte(r.body), &v))
	return id, v.Key
}
