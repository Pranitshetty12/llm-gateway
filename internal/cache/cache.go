// Package cache is an opt-in, tenant-isolated exact-match response cache.
package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Pranitshetty12/llm-gateway/internal/ledger"
	"github.com/Pranitshetty12/llm-gateway/internal/provider"
)

// MaxBytes bounds one cached response.
const MaxBytes = 256 << 10

// Key holds every field that can change the output. Routes are included, so a
// changed provider or upstream model never serves an old answer.
type Key struct {
	Team        string
	Model       string
	Routes      []string // provider id, upstream model and effective output limit, in catalog order
	Messages    []provider.Message
	Temperature *float64
	TopP        *float64
	Stop        []string
	Seed        *int64
}

func (k Key) redis() string {
	raw, _ := json.Marshal(k) // field order is fixed, so equal keys encode equally
	h := sha256.Sum256(raw)
	return "cache:{" + k.Team + "}:" + hex.EncodeToString(h[:])
}

// Entry is a complete response.
type Entry struct {
	Text   string       `json:"t"`
	Finish string       `json:"f"`
	Usage  ledger.Usage `json:"u"`
}

// Cache stores entries in Redis. Every error is a miss.
type Cache struct {
	RDB *redis.Client
	TTL time.Duration
}

// Get returns a hit or nil. Redis trouble bypasses the cache.
func (c *Cache) Get(ctx context.Context, k Key) *Entry {
	raw, err := c.RDB.Get(ctx, k.redis()).Bytes()
	if err != nil {
		return nil
	}
	var e Entry
	if json.Unmarshal(raw, &e) != nil || e.Finish == "" {
		return nil
	}
	return &e
}

// Put stores a complete response. Callers must never pass a partial or failed
// one; responses without a normal finish are refused here as well.
func (c *Cache) Put(ctx context.Context, k Key, e Entry) {
	if (e.Finish != "stop" && e.Finish != "length") || !e.Usage.Valid() || len(e.Text) > MaxBytes {
		return
	}
	raw, _ := json.Marshal(e)
	c.RDB.Set(ctx, k.redis(), raw, c.TTL)
}
