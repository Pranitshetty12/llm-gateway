// Command gwctl migrates, seeds and verifies the database.
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/Pranitshetty12/budget-safe-llm-gateway/internal/ledger"
	"github.com/Pranitshetty12/budget-safe-llm-gateway/internal/seed"
	"github.com/Pranitshetty12/budget-safe-llm-gateway/internal/store"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: gwctl migrate | seed | demo-keys | verify")
		os.Exit(2)
	}
	if err := run(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(cmd string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool, err := store.Open(ctx, os.Getenv("DATABASE_URL"), 2)
	if err != nil {
		return err
	}
	defer pool.Close()
	switch cmd {
	case "migrate":
		return store.Migrate(ctx, pool)
	case "seed":
		if err := store.Migrate(ctx, pool); err != nil {
			return err
		}
		return seed.Demo(ctx, pool, os.Getenv("MOCK_A_URL"), os.Getenv("MOCK_B_URL"))
	case "demo-keys":
		k, err := seed.Issue(ctx, pool)
		if err != nil {
			return err
		}
		fmt.Printf("PLATFORM_KEY=%s\nORG_ADMIN_KEY=%s\nMEMBER_KEY=%s\nOTHER_MEMBER_KEY=%s\nTEAM_ID=%s\nOTHER_TEAM_ID=%s\nORG_ID=%s\n",
			k.Platform, k.OrgAdmin, k.Member, k.OtherMember, k.TeamID, k.OtherTeamID, k.OrgID)
		return nil
	case "verify":
		bad, err := ledger.Verify(ctx, pool)
		if err != nil {
			return err
		}
		for _, b := range bad {
			fmt.Println("VIOLATION", b)
		}
		if len(bad) > 0 {
			return fmt.Errorf("%d ledger violations", len(bad))
		}
		fmt.Println("ledger OK: every invariant holds")
		return nil
	}
	return fmt.Errorf("unknown command %q", cmd)
}
