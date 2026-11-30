-- All money is BIGINT micro-dollars (1 USD = 1,000,000). No floats anywhere.

CREATE TABLE orgs (
  id uuid PRIMARY KEY,
  name text NOT NULL UNIQUE CHECK (length(name) BETWEEN 1 AND 100),
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE teams (
  id uuid PRIMARY KEY,
  org_id uuid NOT NULL REFERENCES orgs(id),
  name text NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
  rpm_limit bigint NOT NULL DEFAULT 0 CHECK (rpm_limit >= 0),   -- 0 = no limit
  tpm_limit bigint NOT NULL DEFAULT 0 CHECK (tpm_limit >= 0),   -- 0 = no limit
  cache_enabled boolean NOT NULL DEFAULT false,
  route_policy text NOT NULL DEFAULT 'priority' CHECK (route_policy IN ('priority','cost','latency')),
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (org_id, name),
  UNIQUE (id, org_id)
);

-- Only the SHA-256 of a key is stored. Keys carry 256 bits of randomness, so a
-- slow password hash would add latency without adding security.
CREATE TABLE api_keys (
  id uuid PRIMARY KEY,
  org_id uuid REFERENCES orgs(id),
  team_id uuid,
  role text NOT NULL CHECK (role IN ('member','org_admin','platform_admin')),
  key_hash bytea NOT NULL UNIQUE CHECK (length(key_hash) = 32),
  prefix text NOT NULL,
  label text NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now(),
  revoked_at timestamptz,
  FOREIGN KEY (team_id, org_id) REFERENCES teams(id, org_id),
  CHECK ((role = 'member' AND team_id IS NOT NULL AND org_id IS NOT NULL)
      OR (role = 'org_admin' AND team_id IS NULL AND org_id IS NOT NULL)
      OR (role = 'platform_admin' AND team_id IS NULL AND org_id IS NULL))
);

CREATE TABLE providers (
  id uuid PRIMARY KEY,
  name text NOT NULL UNIQUE,
  kind text NOT NULL CHECK (kind IN ('openai','anthropic')),
  base_url text NOT NULL,
  -- Name of the environment variable that holds the key, never the key itself.
  api_key_env text NOT NULL DEFAULT '' CHECK (api_key_env = '' OR api_key_env ~ '^PROVIDER_KEY_[A-Z0-9_]+$'),
  enabled boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE models (
  id uuid PRIMARY KEY,
  name text NOT NULL UNIQUE
);

CREATE TABLE model_routes (
  id uuid PRIMARY KEY,
  model_id uuid NOT NULL REFERENCES models(id),
  provider_id uuid NOT NULL REFERENCES providers(id),
  upstream_model text NOT NULL,
  priority int NOT NULL DEFAULT 100,
  max_output_tokens bigint NOT NULL CHECK (max_output_tokens > 0),
  default_output_tokens bigint NOT NULL CHECK (default_output_tokens > 0),
  enabled boolean NOT NULL DEFAULT true,
  CHECK (default_output_tokens <= max_output_tokens),
  UNIQUE (model_id, provider_id, upstream_model)
);

-- Versioned and append-only: an attempt points at the exact version it used.
-- Prices are micro-dollars per million tokens.
CREATE TABLE price_versions (
  id bigserial PRIMARY KEY,
  provider_id uuid NOT NULL REFERENCES providers(id),
  upstream_model text NOT NULL,
  version int NOT NULL,
  bounded boolean NOT NULL DEFAULT true,
  input_per_mtok bigint NOT NULL CHECK (input_per_mtok >= 0),
  cached_per_mtok bigint NOT NULL CHECK (cached_per_mtok >= 0),
  cache_write_per_mtok bigint NOT NULL CHECK (cache_write_per_mtok >= 0),
  output_per_mtok bigint NOT NULL CHECK (output_per_mtok >= 0),
  -- Above this many input tokens the whole request is priced at the long rates. 0 = no long tier.
  long_threshold bigint NOT NULL DEFAULT 0 CHECK (long_threshold >= 0),
  long_input_per_mtok bigint NOT NULL DEFAULT 0 CHECK (long_input_per_mtok >= 0),
  long_cached_per_mtok bigint NOT NULL DEFAULT 0 CHECK (long_cached_per_mtok >= 0),
  long_cache_write_per_mtok bigint NOT NULL DEFAULT 0 CHECK (long_cache_write_per_mtok >= 0),
  long_output_per_mtok bigint NOT NULL DEFAULT 0 CHECK (long_output_per_mtok >= 0),
  source text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (provider_id, upstream_model, version)
);

CREATE TABLE team_models (
  team_id uuid NOT NULL REFERENCES teams(id),
  model_id uuid NOT NULL REFERENCES models(id),
  PRIMARY KEY (team_id, model_id)
);

-- One row per gateway process start. Heartbeats use the database clock only, so
-- clock skew between gateways cannot cause a wrong takeover.
CREATE TABLE gateways (
  id uuid PRIMARY KEY,
  name text NOT NULL,
  started_at timestamptz NOT NULL DEFAULT now(),
  heartbeat_at timestamptz NOT NULL DEFAULT now(),
  stopped_at timestamptz
);

CREATE TABLE requests (
  id uuid PRIMARY KEY,
  org_id uuid NOT NULL,
  team_id uuid NOT NULL,
  api_key_id uuid NOT NULL REFERENCES api_keys(id),
  gateway_id uuid NOT NULL REFERENCES gateways(id),
  model text NOT NULL,
  stream boolean NOT NULL,
  idempotency_key text CHECK (length(idempotency_key) BETWEEN 1 AND 255),
  body_hash bytea,
  status text NOT NULL DEFAULT 'IN_PROGRESS'
    CHECK (status IN ('IN_PROGRESS','COMPLETED','FAILED','REJECTED','CANCELLED','INTERRUPTED')),
  http_status int,
  error_code text,
  created_at timestamptz NOT NULL DEFAULT now(),
  finished_at timestamptz,
  FOREIGN KEY (team_id, org_id) REFERENCES teams(id, org_id),
  UNIQUE (id, team_id),
  UNIQUE (team_id, idempotency_key)
);
CREATE INDEX requests_open ON requests (gateway_id) WHERE status = 'IN_PROGRESS';
CREATE INDEX requests_team_time ON requests (team_id, created_at DESC);

CREATE TABLE budgets (
  team_id uuid PRIMARY KEY REFERENCES teams(id),
  limit_micro bigint NOT NULL DEFAULT 0 CHECK (limit_micro >= 0),
  spent_micro bigint NOT NULL DEFAULT 0 CHECK (spent_micro >= 0),
  reserved_micro bigint NOT NULL DEFAULT 0 CHECK (reserved_micro >= 0),
  unknown_micro bigint NOT NULL DEFAULT 0 CHECK (unknown_micro >= 0)
) WITH (fillfactor = 50);  -- room for HOT updates on this hot row

CREATE TABLE attempts (
  id uuid PRIMARY KEY,
  request_id uuid NOT NULL,
  team_id uuid NOT NULL,
  seq int NOT NULL,
  gateway_id uuid NOT NULL REFERENCES gateways(id),
  provider_id uuid NOT NULL REFERENCES providers(id),
  upstream_model text NOT NULL,
  price_version_id bigint NOT NULL REFERENCES price_versions(id),
  state text NOT NULL CHECK (state IN ('RESERVED','SENT','SETTLED','RELEASED','UNKNOWN')),
  reserved_micro bigint NOT NULL CHECK (reserved_micro >= 0),
  charged_micro bigint CHECK (charged_micro >= 0),
  input_bound bigint NOT NULL,
  max_output bigint NOT NULL,
  input_tokens bigint, cached_tokens bigint, cache_write_tokens bigint, output_tokens bigint,
  reason text NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now(),
  sent_at timestamptz,
  finished_at timestamptz,
  FOREIGN KEY (request_id, team_id) REFERENCES requests(id, team_id),
  UNIQUE (request_id, seq),
  CHECK ((state = 'SETTLED') = (charged_micro IS NOT NULL))
);
CREATE INDEX attempts_open ON attempts (gateway_id) WHERE state IN ('RESERVED','SENT');
CREATE INDEX attempts_unknown ON attempts (team_id) WHERE state = 'UNKNOWN';

-- The append-only ledger. Balances are the sum of the deltas.
CREATE TABLE ledger_entries (
  id bigserial PRIMARY KEY,
  team_id uuid NOT NULL REFERENCES teams(id),
  attempt_id uuid REFERENCES attempts(id),
  kind text NOT NULL CHECK (kind IN ('BUDGET_SET','RESERVE','SEND','SETTLE','RELEASE','UNKNOWN')),
  d_limit bigint NOT NULL DEFAULT 0,
  d_spent bigint NOT NULL DEFAULT 0 CHECK (d_spent >= 0),
  d_reserved bigint NOT NULL DEFAULT 0,
  d_unknown bigint NOT NULL DEFAULT 0,
  actor text NOT NULL,
  reason text NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now(),
  CHECK ((kind = 'BUDGET_SET') = (attempt_id IS NULL)),
  UNIQUE (attempt_id, kind)   -- each transition can be recorded at most once
);
CREATE INDEX ledger_team ON ledger_entries (team_id, id);

CREATE TABLE alerts (
  id bigserial PRIMARY KEY,
  team_id uuid REFERENCES teams(id),
  attempt_id uuid,
  kind text NOT NULL,
  detail jsonb NOT NULL DEFAULT '{}',
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE audit_log (
  id bigserial PRIMARY KEY,
  org_id uuid,
  actor_key_id uuid,
  action text NOT NULL,
  target text NOT NULL DEFAULT '',
  detail jsonb NOT NULL DEFAULT '{}',
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE provider_events (
  id bigserial PRIMARY KEY,
  provider_id uuid NOT NULL REFERENCES providers(id),
  request_id uuid,
  gateway_id uuid,
  kind text NOT NULL,
  detail text NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX provider_events_time ON provider_events (created_at DESC);

CREATE FUNCTION forbid_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END $$;
CREATE TRIGGER ledger_append_only BEFORE UPDATE OR DELETE ON ledger_entries FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER ledger_no_truncate BEFORE TRUNCATE ON ledger_entries FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();
CREATE TRIGGER audit_append_only BEFORE UPDATE OR DELETE ON audit_log FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER audit_no_truncate BEFORE TRUNCATE ON audit_log FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();
CREATE TRIGGER prices_append_only BEFORE UPDATE OR DELETE ON price_versions FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER prices_no_truncate BEFORE TRUNCATE ON price_versions FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();
