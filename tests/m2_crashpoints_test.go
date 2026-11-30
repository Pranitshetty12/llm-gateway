package tests

import (
	"testing"
	"time"
)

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
