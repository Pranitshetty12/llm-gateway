-- Every money transition is one function call, so it is one atomic statement and
-- one round trip. Lock order is always request -> attempt -> budget.

-- Reserve. The conditional UPDATE is the hard-budget check: Postgres locks the
-- budget row and re-evaluates the WHERE clause on the latest committed version,
-- so two gateways can never both pass on the same remaining money.
CREATE FUNCTION ledger_reserve(p_attempt uuid, p_request uuid, p_team uuid, p_gateway uuid,
  p_provider uuid, p_upstream text, p_price bigint, p_amount bigint, p_in bigint, p_out bigint)
RETURNS text LANGUAGE plpgsql AS $$
DECLARE v_seq int;
BEGIN
  IF p_amount < 0 THEN RAISE EXCEPTION 'negative reservation'; END IF;
  -- Only the gateway that currently owns the request may fund attempts for it.
  PERFORM 1 FROM requests WHERE id = p_request AND team_id = p_team
    AND gateway_id = p_gateway AND status = 'IN_PROGRESS' FOR SHARE;
  IF NOT FOUND THEN RETURN 'NOT_OWNER'; END IF;

  UPDATE budgets SET reserved_micro = reserved_micro + p_amount
   WHERE team_id = p_team
     AND spent_micro + reserved_micro + unknown_micro + p_amount <= limit_micro;
  IF NOT FOUND THEN RETURN 'INSUFFICIENT'; END IF;

  SELECT coalesce(max(seq), 0) + 1 INTO v_seq FROM attempts WHERE request_id = p_request;
  INSERT INTO attempts (id, request_id, team_id, seq, gateway_id, provider_id, upstream_model,
    price_version_id, state, reserved_micro, input_bound, max_output)
  VALUES (p_attempt, p_request, p_team, v_seq, p_gateway, p_provider, p_upstream,
    p_price, 'RESERVED', p_amount, p_in, p_out);
  INSERT INTO ledger_entries (team_id, attempt_id, kind, d_reserved, actor)
  VALUES (p_team, p_attempt, 'RESERVE', p_amount, p_gateway::text);
  RETURN 'OK';
END $$;

-- Must commit before any network I/O to the provider.
CREATE FUNCTION ledger_send(p_attempt uuid, p_gateway uuid) RETURNS text LANGUAGE plpgsql AS $$
DECLARE v_team uuid;
BEGIN
  UPDATE attempts SET state = 'SENT', sent_at = now()
   WHERE id = p_attempt AND gateway_id = p_gateway AND state = 'RESERVED'
   RETURNING team_id INTO v_team;
  IF NOT FOUND THEN RETURN 'INVALID'; END IF;
  INSERT INTO ledger_entries (team_id, attempt_id, kind, actor)
  VALUES (v_team, p_attempt, 'SEND', p_gateway::text);
  RETURN 'OK';
END $$;

-- Charge actual usage and release the remainder, exactly once. Settling from
-- UNKNOWN is how late evidence is applied. A charge above the reservation is
-- recorded in full and raises an alert.
CREATE FUNCTION ledger_settle(p_attempt uuid, p_charge bigint, p_in bigint, p_cached bigint,
  p_cache_write bigint, p_out bigint, p_actor text, p_reason text) RETURNS text LANGUAGE plpgsql AS $$
DECLARE a attempts; v_res bigint := 0; v_unk bigint := 0; v_held bigint;
BEGIN
  IF p_charge < 0 THEN RAISE EXCEPTION 'negative charge'; END IF;
  SELECT * INTO a FROM attempts WHERE id = p_attempt FOR UPDATE;
  IF NOT FOUND THEN RETURN 'NOT_FOUND'; END IF;
  IF a.state = 'SETTLED' THEN
    RETURN CASE WHEN a.charged_micro = p_charge THEN 'ALREADY' ELSE 'INVALID' END;
  ELSIF a.state = 'SENT' THEN v_res := a.reserved_micro;
  ELSIF a.state = 'UNKNOWN' THEN v_unk := a.reserved_micro;
  ELSIF a.state = 'RELEASED' AND a.reason LIKE 'reconciled%' THEN
    NULL;  -- reconciliation was wrong: nothing is held any more, so the charge is an overrun
  ELSE RETURN 'INVALID';
  END IF;
  v_held := v_res + v_unk;

  UPDATE budgets SET spent_micro = spent_micro + p_charge,
    reserved_micro = reserved_micro - v_res, unknown_micro = unknown_micro - v_unk
   WHERE team_id = a.team_id;
  UPDATE attempts SET state = 'SETTLED', charged_micro = p_charge, input_tokens = p_in,
    cached_tokens = p_cached, cache_write_tokens = p_cache_write, output_tokens = p_out,
    reason = p_reason, finished_at = now() WHERE id = p_attempt;
  INSERT INTO ledger_entries (team_id, attempt_id, kind, d_spent, d_reserved, d_unknown, actor, reason)
  VALUES (a.team_id, p_attempt, 'SETTLE', p_charge, -v_res, -v_unk, p_actor, p_reason);
  IF p_charge > v_held THEN
    INSERT INTO alerts (team_id, attempt_id, kind, detail)
    VALUES (a.team_id, p_attempt, 'RESERVATION_EXCEEDED',
      jsonb_build_object('held_micro', v_held, 'charged_micro', p_charge));
    RETURN 'OVERRUN';
  END IF;
  RETURN 'OK';
END $$;

-- Release is legal only when nothing was sent, or when reconciliation proved it.
CREATE FUNCTION ledger_release(p_attempt uuid, p_proof text, p_actor text, p_reason text)
RETURNS text LANGUAGE plpgsql AS $$
DECLARE a attempts; v_res bigint := 0; v_unk bigint := 0;
BEGIN
  SELECT * INTO a FROM attempts WHERE id = p_attempt FOR UPDATE;
  IF NOT FOUND THEN RETURN 'NOT_FOUND'; END IF;
  IF a.state = 'RELEASED' THEN RETURN 'ALREADY';
  ELSIF a.state = 'RESERVED' THEN v_res := a.reserved_micro;   -- SENT never committed
  ELSIF a.state = 'SENT' AND p_proof = 'NO_CONNECTION' THEN v_res := a.reserved_micro;
  ELSIF a.state = 'UNKNOWN' AND p_proof = 'RECONCILED' THEN
    v_unk := a.reserved_micro; p_reason := 'reconciled: ' || p_reason;
  ELSE RETURN 'INVALID';
  END IF;
  UPDATE budgets SET reserved_micro = reserved_micro - v_res, unknown_micro = unknown_micro - v_unk
   WHERE team_id = a.team_id;
  UPDATE attempts SET state = 'RELEASED', reason = p_reason, finished_at = now() WHERE id = p_attempt;
  INSERT INTO ledger_entries (team_id, attempt_id, kind, d_reserved, d_unknown, actor, reason)
  VALUES (a.team_id, p_attempt, 'RELEASE', -v_res, -v_unk, p_actor, p_reason);
  RETURN 'OK';
END $$;

-- Outcome uncertain: the money stays held.
CREATE FUNCTION ledger_unknown(p_attempt uuid, p_actor text, p_reason text) RETURNS text LANGUAGE plpgsql AS $$
DECLARE a attempts;
BEGIN
  SELECT * INTO a FROM attempts WHERE id = p_attempt FOR UPDATE;
  IF NOT FOUND THEN RETURN 'NOT_FOUND'; END IF;
  IF a.state = 'UNKNOWN' THEN RETURN 'ALREADY'; END IF;
  IF a.state <> 'SENT' THEN RETURN 'INVALID'; END IF;
  UPDATE budgets SET reserved_micro = reserved_micro - a.reserved_micro,
    unknown_micro = unknown_micro + a.reserved_micro WHERE team_id = a.team_id;
  UPDATE attempts SET state = 'UNKNOWN', reason = p_reason WHERE id = p_attempt;
  INSERT INTO ledger_entries (team_id, attempt_id, kind, d_reserved, d_unknown, actor, reason)
  VALUES (a.team_id, p_attempt, 'UNKNOWN', -a.reserved_micro, a.reserved_micro, p_actor, p_reason);
  RETURN 'OK';
END $$;

-- An admin may lower a budget below current use. That only blocks new spending.
CREATE FUNCTION ledger_set_budget(p_team uuid, p_limit bigint, p_actor text) RETURNS text LANGUAGE plpgsql AS $$
DECLARE v_old bigint;
BEGIN
  INSERT INTO budgets (team_id) VALUES (p_team) ON CONFLICT DO NOTHING;
  SELECT limit_micro INTO v_old FROM budgets WHERE team_id = p_team FOR UPDATE;
  UPDATE budgets SET limit_micro = p_limit WHERE team_id = p_team;
  INSERT INTO ledger_entries (team_id, kind, d_limit, actor) VALUES (p_team, 'BUDGET_SET', p_limit - v_old, p_actor);
  RETURN 'OK';
END $$;

-- Balances rebuilt from the ledger alone.
CREATE VIEW ledger_balances AS
SELECT team_id, sum(d_limit)::bigint AS limit_micro, sum(d_spent)::bigint AS spent_micro,
  sum(d_reserved)::bigint AS reserved_micro, sum(d_unknown)::bigint AS unknown_micro
FROM ledger_entries GROUP BY team_id;
