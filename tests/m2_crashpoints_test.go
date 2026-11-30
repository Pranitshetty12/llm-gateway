package tests

import (
	"testing"
	"time"
)

// TestCrashAroundReleaseAndUnknown covers the two other ways an attempt closes.
// Losing the proof that nothing was sent must hold the money, not release it.
func TestCrashAroundReleaseAndUnknown(t *testing.T) {
	e := newEnv(t)
	e.exec(`UPDATE providers SET enabled = false WHERE name = 'mock-b'`)
	healthy := e.gateway("healthy")
	run := func(point, state string) {
		t.Helper()
		id, key := e.team(healthy.url, 1_000_000)
		victim := e.gateway("victim", "FAILPOINT="+point, "MAX_ATTEMPTS=1")
		if _, err := e.do("POST", victim.url+"/v1/chat/completions", key, chatBody); err == nil {
			t.Fatal("the gateway should have crashed")
		}
		e.eventually(15*time.Second, "recovery", func() bool { return e.balance(id).Reserved == 0 })
		if st := e.states(id); len(st) != 1 || st[state] != 1 {
			t.Fatalf("%s: %v", point, st)
		}
		e.verify()
	}
	e.control(e.mockA, `{"mode":"status","status":500}`)
	run("before_close", "UNKNOWN")
	run("after_close", "UNKNOWN")
	e.exec(`UPDATE providers SET base_url = 'http://127.0.0.1:1/v1' WHERE name = 'mock-a'`)
	time.Sleep(2500 * time.Millisecond)
	run("before_close", "UNKNOWN")
	run("after_close", "RELEASED")
}

// TestCrashAtEveryTransition kills the gateway process exactly before and after
// each state change and checks what recovery does with the money.
func TestCrashAtEveryTransition(t *testing.T) {
	e := newEnv(t)
	healthy := e.gateway("healthy")
	for _, c := range []struct {
		point, state string
		held         bool
	}{
		{"before_reserve", "", false},        // nothing existed
		{"after_reserve", "RELEASED", false}, // SENT never committed: certain
		{"after_sent", "UNKNOWN", true},      // network I/O may have started
		{"after_response", "UNKNOWN", true},  // provider billed, outcome lost
		{"before_settle", "UNKNOWN", true},
		{"after_settle", "SETTLED", false}, // exactly one charge
	} {
		t.Run(c.point, func(t *testing.T) {
			id, key := e.team(healthy.url, 1_000_000)
			victim := e.gateway("victim", "FAILPOINT="+c.point)
			if _, err := e.do("POST", victim.url+"/v1/chat/completions", key, chatBody); err == nil {
				t.Fatal("the gateway should have crashed")
			}
			e.eventually(15*time.Second, "recovery", func() bool {
				return e.balance(id).Reserved == 0 && e.count(`SELECT count(*) FROM requests WHERE team_id = $1 AND status = 'IN_PROGRESS'`, id) == 0
			})
			st, b := e.states(id), e.balance(id)
			if c.state == "" && len(st) != 0 || c.state != "" && (len(st) != 1 || st[c.state] != 1) {
				t.Fatalf("states %v", st)
			}
			if c.held != (b.Unknown > 0) || (c.state == "SETTLED") != (b.Spent > 0) {
				t.Fatalf("balance %+v", b)
			}
			// UNKNOWN is never refunded because time passed.
			if c.held {
				time.Sleep(3 * time.Second)
				if e.balance(id) != b {
					t.Fatalf("held money changed without evidence: %+v -> %+v", b, e.balance(id))
				}
			}
			e.verify()
		})
	}
}
