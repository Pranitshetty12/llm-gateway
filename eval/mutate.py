"""Breaks critical rules one at a time on a throwaway branch and records which
tests notice. Needs TEST_DATABASE_URL and TEST_REDIS_URL and a clean checkout."""
import json, pathlib, re, subprocess, sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
M = [
    ("hard budget check removed", "internal/store/migrations/0002_ledger.sql",
     "AND spent_micro + reserved_micro + unknown_micro + p_amount <= limit_micro", "AND true"),
    ("crashed SENT attempts refunded instead of held", "internal/ledger/ledger.go",
     'err = l.MarkUnknown(ctx, o.id, "gateway lost after send")', 'err = l.ReleaseUnsent(ctx, o.id, true, "gateway lost after send")'),
    ("settling keeps the reservation", "internal/store/migrations/0002_ledger.sql",
     "ELSIF a.state = 'SENT' THEN v_res := a.reserved_micro;\n  ELSIF a.state = 'UNKNOWN' THEN v_unk", "ELSIF a.state = 'SENT' THEN v_res := 0;\n  ELSIF a.state = 'UNKNOWN' THEN v_unk"),
    ("failover allowed after output started", "internal/httpapi/chat.go", "if !retry || c.stream || ctx.Err() != nil {", "if !retry || ctx.Err() != nil {"),
    ("tenant check removed from team admin", "internal/httpapi/admin.go",
     "err == nil && who.Role != auth.PlatformAdmin && org != who.OrgID {\n\t\treturn \"\", \"\"", "err == nil && false && org != who.OrgID {\n\t\treturn \"\", \"\""),
    ("cache key ignores the team", "internal/httpapi/stream.go", "c.key = &cache.Key{Team: c.who.TeamID,", "c.key = &cache.Key{Team: \"shared\","),
    ("provider 5xx treated as not billed", "internal/provider/provider.go", "if refusals[resp.StatusCode] {", "if true {"),
]

# A catch counts only if one of the tests written for that rule failed.
EXPECT = {'hard budget check removed': ['TestGate', 'TestLedgerStateMachine'],
          'crashed SENT attempts refunded instead of held': ['TestCrashAtEveryTransition'],
          'settling keeps the reservation': ['TestLedgerStateMachine'],
          'failover allowed after output started': ['TestNoFailoverAfterOutput'],
          'tenant check removed from team admin': ['TestAuthAndTenancy'],
          'cache key ignores the team': ['TestCache'],
          'provider 5xx treated as not billed': ['TestFailover', 'TestStatusClassification']}


def git(*a):
    return subprocess.run(["git", *a], cwd=ROOT, check=True, capture_output=True, text=True).stdout.strip()


def tests():
    r = subprocess.run(["go", "test", "-count=1", "-timeout", "12m", "./internal/...", "./tests/..."], cwd=ROOT, capture_output=True, text=True)
    return r.returncode, sorted(set(re.findall(r"^--- FAIL: (\w+)", r.stdout, re.M))), r.stdout + r.stderr


if git("status", "--porcelain", "--untracked-files=no"):
    sys.exit("the checkout has uncommitted changes")
start = git("rev-parse", "--abbrev-ref", "HEAD")
commit = git("rev-parse", "HEAD")
git("switch", "-C", "mutation-check")
out = {"commit": commit, "mutations": []}
try:
    code, failed, log = tests()
    out["baseline_passes"] = code == 0
    print("baseline passes:", code == 0, failed)
    if code:
        sys.exit(log[-3000:])
    for name, path, old, new in M:
        f = ROOT / path
        text = f.read_text(encoding="utf-8")
        assert text.count(old) == 1, (name, text.count(old))
        f.write_text(text.replace(old, new), encoding="utf-8", newline="\n")
        try:
            b = subprocess.run(["go", "build", "./..."], cwd=ROOT, capture_output=True, text=True)
            assert b.returncode == 0, (name, "does not compile, so a failure would prove nothing", b.stderr)
            code, failed, _ = tests()
        finally:
            f.write_text(text, encoding="utf-8", newline="\n")
        out["mutations"].append({"name": name, "file": path, "caught": bool(set(failed) & set(EXPECT[name])), "expected": EXPECT[name], "failed_tests": failed})
        print(("CAUGHT " if set(failed) & set(EXPECT[name]) else "MISSED ") + name, failed, flush=True)
finally:
    git("switch", start if start != "HEAD" else "--detach", *([commit] if start == "HEAD" else []))
    git("branch", "-D", "mutation-check")
p = ROOT / "results/raw/mutation.json"
p.parent.mkdir(parents=True, exist_ok=True)
p.write_text(json.dumps(out, indent=1) + "\n", newline="\n")
sys.exit(0 if all(m["caught"] for m in out["mutations"]) else 1)
