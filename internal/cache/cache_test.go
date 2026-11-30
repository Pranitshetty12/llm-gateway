package cache

import (
	"testing"

	"github.com/Pranitshetty12/llm-gateway/internal/provider"
)

// Every field must change the key; equal input must not.
func TestKeyCoversEveryField(t *testing.T) {
	f, g, s := 0.5, 0.6, int64(1)
	base := func() Key {
		return Key{Team: "t", Model: "m", Routes: []string{"r"}, Messages: []provider.Message{{Role: "user", Content: "x"}}}
	}
	seen := map[string]string{base().redis(): "base"}
	if base().redis() != base().redis() {
		t.Fatal("not deterministic")
	}
	for name, change := range map[string]func(*Key){
		"team":    func(k *Key) { k.Team = "u" },
		"model":   func(k *Key) { k.Model = "n" },
		"routes":  func(k *Key) { k.Routes = []string{"q"} },
		"content": func(k *Key) { k.Messages[0].Content = "y" },
		"role":    func(k *Key) { k.Messages[0].Role = "system" },
		"temp":    func(k *Key) { k.Temperature = &f },
		"temp2":   func(k *Key) { k.Temperature = &g },
		"topp":    func(k *Key) { k.TopP = &f },
		"stop":    func(k *Key) { k.Stop = []string{"a"} },
		"seed":    func(k *Key) { k.Seed = &s },
		// Splitting content differently must not collide.
		"split": func(k *Key) { k.Messages = append(k.Messages, provider.Message{Role: "user", Content: ""}) },
	} {
		k := base()
		change(&k)
		if other, dup := seen[k.redis()]; dup {
			t.Errorf("%s collides with %s", name, other)
		}
		seen[k.redis()] = name
	}
}
