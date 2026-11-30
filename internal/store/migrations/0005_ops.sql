-- Breaker state is local to each gateway; heartbeats publish it for the dashboard.
ALTER TABLE gateways ADD COLUMN health jsonb NOT NULL DEFAULT '{}', ADD COLUMN in_flight bigint NOT NULL DEFAULT 0;
CREATE INDEX requests_time ON requests (created_at DESC);
CREATE INDEX audit_time ON audit_log (org_id, id DESC);
