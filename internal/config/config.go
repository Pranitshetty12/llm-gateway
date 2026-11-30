// Package config reads settings from the environment.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is one gateway's settings.
type Config struct {
	ListenAddr, Name, DatabaseURL, RedisURL string
	DBConns                                 int32
	AllowHosts                              map[string]bool // private/HTTP provider hosts, for the mocks
	MaxBody                                 int64
	RequestTimeout, FirstByte, Idle, Write  time.Duration
	MaxAttempts                             int
	MaxInFlight                             int
	ProviderConns                           int
	Heartbeat, DeadAfter, SentMax           time.Duration
	DrainTimeout                            time.Duration
	BreakerFailures                         int
	BreakerCooldown                         time.Duration
	MetricsAddr                             string
	CacheTTL, ReconcileAge                  time.Duration
	DemoControls                            bool
	NaiveBudget                             bool
}

// Load reads and validates the environment.
func Load() (c Config, err error) {
	dur := func(k string, d time.Duration) time.Duration {
		v := os.Getenv(k)
		if v == "" {
			return d
		}
		x, e := time.ParseDuration(v)
		if e != nil || x <= 0 {
			err = fmt.Errorf("%s: invalid duration", k)
		}
		return x
	}
	num := func(k string, d int) int {
		v := os.Getenv(k)
		if v == "" {
			return d
		}
		x, e := strconv.Atoi(v)
		if e != nil || x <= 0 {
			err = fmt.Errorf("%s: invalid number", k)
		}
		return x
	}
	str := func(k, d string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return d
	}
	host, _ := os.Hostname()
	c = Config{
		ListenAddr: str("LISTEN_ADDR", ":8080"), Name: str("GATEWAY_NAME", host),
		DatabaseURL: os.Getenv("DATABASE_URL"), RedisURL: os.Getenv("REDIS_URL"),
		DBConns: int32(num("DB_CONNS", 20)), AllowHosts: map[string]bool{},
		MaxBody:        int64(num("MAX_BODY_BYTES", 256<<10)),
		RequestTimeout: dur("REQUEST_TIMEOUT", 120*time.Second), FirstByte: dur("FIRST_BYTE_TIMEOUT", 30*time.Second),
		Idle: dur("IDLE_TIMEOUT", 20*time.Second), Write: dur("WRITE_TIMEOUT", 10*time.Second),
		MaxAttempts: num("MAX_ATTEMPTS", 3), MaxInFlight: num("MAX_IN_FLIGHT", 2000), ProviderConns: num("PROVIDER_CONNS", 1000),
		Heartbeat: dur("HEARTBEAT", 2*time.Second), DeadAfter: dur("DEAD_AFTER", 15*time.Second),
		DrainTimeout:    dur("DRAIN_TIMEOUT", 20*time.Second),
		BreakerFailures: num("BREAKER_FAILURES", 5), BreakerCooldown: dur("BREAKER_COOLDOWN", 10*time.Second),
	}
	c.SentMax = dur("SENT_MAX", c.RequestTimeout+5*time.Minute)
	for _, h := range strings.Split(os.Getenv("ALLOW_PRIVATE_PROVIDER_HOSTS"), ",") {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			c.AllowHosts[h] = true
		}
	}
	c.MetricsAddr = os.Getenv("METRICS_ADDR")
	c.CacheTTL = dur("CACHE_TTL", 5*time.Minute)
	// Nothing may be declared unbilled while its request could still be running.
	c.ReconcileAge = dur("RECONCILE_MIN_AGE", c.SentMax)
	c.DemoControls = os.Getenv("DEMO_CONTROLS") == "1"
	// The unsafe baseline exists only to be measured against.
	c.NaiveBudget = os.Getenv("UNSAFE_NAIVE_BUDGET_BASELINE") == "1"
	if err == nil && (c.DatabaseURL == "" || c.RedisURL == "") {
		err = fmt.Errorf("DATABASE_URL and REDIS_URL are required")
	}
	if err == nil && c.ReconcileAge < c.RequestTimeout {
		err = fmt.Errorf("RECONCILE_MIN_AGE must not be below REQUEST_TIMEOUT")
	}
	if err == nil && c.DeadAfter < 3*c.Heartbeat {
		err = fmt.Errorf("DEAD_AFTER must be at least three heartbeats")
	}
	return c, err
}
