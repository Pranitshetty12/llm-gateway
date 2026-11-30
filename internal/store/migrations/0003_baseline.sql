-- Used only by the deliberately unsafe check-then-deduct baseline, which exists
-- to be measured against the real ledger.
CREATE TABLE naive_spend (
  team_id uuid PRIMARY KEY REFERENCES teams(id),
  spent_micro bigint NOT NULL DEFAULT 0
);
