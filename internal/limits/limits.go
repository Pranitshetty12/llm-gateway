// Package limits enforces distributed request and token rate limits in Redis.
package limits

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

// ErrUnavailable means Redis could not answer. Callers fail closed.
var ErrUnavailable = errors.New("rate limiter unavailable")

// take checks both token buckets and takes from both or neither. It uses the
// Redis clock, so gateway clock skew has no effect.
var take = redis.NewScript(`
local t = redis.call('TIME')
local now = t[1] * 1000 + math.floor(t[2] / 1000)
local need = {1, tonumber(ARGV[3])}
local lim = {tonumber(ARGV[1]), tonumber(ARGV[2])}
local h = redis.call('HMGET', KEYS[1], 'r', 't', 'ts')
local ts = tonumber(h[3]) or now
local lvl, wait = {}, 0
for i = 1, 2 do
  if lim[i] > 0 then
    if need[i] > lim[i] then return -1 end
    local v = math.min(lim[i], (tonumber(h[i]) or lim[i]) + math.max(0, now - ts) * lim[i] / 60000)
    if v < need[i] then wait = math.max(wait, math.ceil((need[i] - v) * 60000 / lim[i])) end
    lvl[i] = v
  end
end
if wait > 0 then return wait end
for i = 1, 2 do
  if lvl[i] then redis.call('HSET', KEYS[1], i == 1 and 'r' or 't', tostring(lvl[i] - need[i])) end
end
redis.call('HSET', KEYS[1], 'ts', math.max(now, ts))
redis.call('PEXPIRE', KEYS[1], 120000)
return 0`)

// giveBack returns unused estimated tokens, never above the limit.
var giveBack = redis.NewScript(`
local v = redis.call('HGET', KEYS[1], 't')
if v then redis.call('HSET', KEYS[1], 't', tostring(math.min(tonumber(ARGV[1]), v + ARGV[2]))) end
return 0`)

// Limiter talks to Redis with short timeouts.
type Limiter struct{ RDB *redis.Client }

// New connects lazily.
func New(url string) (*Limiter, error) {
	o, err := redis.ParseURL(url)
	if err != nil {
		return nil, errors.New("REDIS_URL is invalid")
	}
	o.DialTimeout, o.ReadTimeout, o.WriteTimeout = 500*time.Millisecond, 500*time.Millisecond, 500*time.Millisecond
	o.MaxRetries = -1
	return &Limiter{redis.NewClient(o)}, nil
}

func key(team string) string { return "rl:{" + team + "}" }

// Take spends one request and tokens. retry > 0 means limited; tooBig means the
// request can never fit. Zero limits mean unlimited and skip Redis.
func (l *Limiter) Take(ctx context.Context, team string, rpm, tpm, tokens int64) (retry time.Duration, tooBig bool, err error) {
	if rpm == 0 && tpm == 0 {
		return 0, false, nil
	}
	n, err := take.Run(ctx, l.RDB, []string{key(team)}, rpm, tpm, tokens).Int64()
	if err != nil {
		return 0, false, ErrUnavailable
	}
	if n < 0 {
		return 0, true, nil
	}
	return time.Duration(n) * time.Millisecond, false, nil
}

// GiveBack returns tokens that were estimated but not used. Best effort: losing
// it only makes the limit stricter.
func (l *Limiter) GiveBack(ctx context.Context, team string, tpm, tokens int64) {
	if tpm > 0 && tokens > 0 {
		giveBack.Run(ctx, l.RDB, []string{key(team)}, tpm, tokens)
	}
}
