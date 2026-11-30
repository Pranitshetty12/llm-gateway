// Command gwctl migrates, seeds and verifies the database.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Pranitshetty12/llm-gateway/internal/ledger"
	"github.com/Pranitshetty12/llm-gateway/internal/reconcile"
	"github.com/Pranitshetty12/llm-gateway/internal/seed"
	"github.com/Pranitshetty12/llm-gateway/internal/store"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: gwctl migrate | seed | demo-keys | verify | reconcile PROVIDER EXPORT_URL_OR_FILE")
		os.Exit(2)
	}
	if err := run(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// reconcileExport resolves UNKNOWN attempts from a complete usage export.
func reconcileExport(ctx context.Context, pool *pgxpool.Pool, provider, src string) error {
	var in io.ReadCloser
	if strings.HasPrefix(src, "http") {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
		if err != nil {
			return err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return fmt.Errorf("export returned HTTP %d", resp.StatusCode)
		}
		in = resp.Body
	} else {
		f, err := os.Open(src)
		if err != nil {
			return err
		}
		in = f
	}
	defer in.Close()
	var x reconcile.Export
	if err := json.NewDecoder(io.LimitReader(in, 256<<20)).Decode(&x); err != nil {
		return err
	}
	age := 7 * time.Minute
	if v, err := time.ParseDuration(os.Getenv("RECONCILE_MIN_AGE")); err == nil {
		age = v
	}
	r, err := reconcile.Apply(ctx, &ledger.Ledger{Pool: pool}, provider, x, age, "gwctl")
	fmt.Printf("settled %d, released %d, still held %d\n", r.Settled, r.Released, r.Kept)
	return err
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
	case "reconcile":
		if len(os.Args) != 4 {
			return fmt.Errorf("usage: gwctl reconcile PROVIDER EXPORT_URL_OR_FILE")
		}
		return reconcileExport(ctx, pool, os.Args[2], os.Args[3])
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
