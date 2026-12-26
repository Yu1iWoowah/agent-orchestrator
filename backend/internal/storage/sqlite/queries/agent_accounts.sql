-- Subscription accounts AO launches Claude Code and Codex with.

-- name: ListAgentAccounts :many
SELECT * FROM agent_accounts ORDER BY provider, created_at, id;

-- name: CreateAgentAccount :exec
INSERT INTO agent_accounts (id, provider, home, email, plan, created_at, profile_kind,label,disabled_at,retired_at)
VALUES (?, ?, ?, ?, ?, ?, ?,?,?,?);

-- name: UpdateAgentAccountKeyHint :execrows
UPDATE agent_accounts SET key_hint = ? WHERE id = ?;

-- name: UpdateAgentAccountIdentity :execrows
UPDATE agent_accounts SET label = ?, color = ? WHERE id = ?;

-- The "This computer" accounts have no agent_accounts row; their name and
-- color live here, keyed by account id.
-- name: ListDeviceAgentAccountIdentities :many
SELECT * FROM device_agent_account_identities ORDER BY account_id;

-- name: SetDeviceAgentAccountIdentity :exec
INSERT INTO device_agent_account_identities (account_id, name, color) VALUES (?, ?, ?)
ON CONFLICT (account_id) DO UPDATE SET name = excluded.name, color = excluded.color;

-- name: DeleteAgentAccount :exec
UPDATE agent_accounts SET retired_at = CURRENT_TIMESTAMP, disabled_at = CURRENT_TIMESTAMP WHERE id = ? AND retired_at IS NULL;

-- name: DeleteAgentAccountDefaultFor :exec
DELETE FROM agent_account_defaults WHERE account_id = ?;

-- name: GetAgentAccountDefault :one
SELECT account_id FROM agent_account_defaults WHERE provider = ?;

-- name: SetAgentAccountDefault :exec
INSERT INTO agent_account_defaults (provider, account_id) VALUES (?, ?)
ON CONFLICT (provider) DO UPDATE SET account_id = excluded.account_id;

-- name: BindSessionAgentAccount :exec
INSERT INTO session_agent_accounts (session_id, provider, account_id, bound_at, resolution_source)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (session_id, provider, bound_at) DO UPDATE SET account_id = excluded.account_id, resolution_source = excluded.resolution_source;

-- name: DeleteProvisionalProviderSwitchAccount :exec
DELETE FROM session_agent_accounts
WHERE session_id = ? AND provider = ? AND account_id = ? AND bound_at = ?;

-- name: GetSessionAgentAccount :one
SELECT account_id FROM session_agent_accounts
WHERE session_id = ? AND provider = ?
ORDER BY bound_at DESC
LIMIT 1;

-- name: RunningAgentAccounts :many
SELECT DISTINCT CAST(COALESCE(
    (SELECT a.account_id FROM session_agent_accounts a
     WHERE a.session_id = s.id AND a.provider = sqlc.arg(provider)
     ORDER BY a.bound_at DESC LIMIT 1),
    (SELECT account_id FROM agent_account_defaults WHERE provider = sqlc.arg(provider)),
    sqlc.arg(device_id)
) AS TEXT) AS account_id
FROM sessions s
WHERE s.harness = sqlc.arg(harness) AND s.is_terminated = 0 AND s.is_task_preparation = 0
  AND s.hibernated_at IS NULL AND s.activity_state <> 'exited';

-- Only a known source-time binding can prove that a turn used another account.
-- name: SessionAgentAccountChangedSince :one
SELECT EXISTS (
    SELECT 1 FROM sessions s
    JOIN session_agent_accounts source ON source.session_id = s.id
      AND source.provider = CASE s.harness WHEN 'claude-code' THEN 'claude' WHEN 'codex' THEN 'codex' ELSE '' END
    WHERE s.id = sqlc.arg(session_id)
      AND source.bound_at = (
          SELECT MAX(a.bound_at) FROM session_agent_accounts a
          WHERE a.session_id = s.id AND a.provider = source.provider
            AND a.bound_at <= sqlc.arg(requested_at)
      )
      AND source.account_id <> (
          SELECT a.account_id FROM session_agent_accounts a
          WHERE a.session_id = s.id AND a.provider = source.provider
          ORDER BY a.bound_at DESC LIMIT 1
      )
);

-- Account changes invalidate only this session's active provider's pending work.
-- name: CancelSessionTurnAutoResume :exec
UPDATE conversation_turns
SET usage_limit_auto_resume = 0, usage_limit_resume_error = ''
WHERE handled_by_session_id = sqlc.arg(session_id) AND usage_limit_auto_resume = 1
  AND EXISTS (
      SELECT 1 FROM sessions s WHERE s.id = conversation_turns.handled_by_session_id
        AND CASE s.harness WHEN 'claude-code' THEN 'claude' WHEN 'codex' THEN 'codex' ELSE '' END = CAST(sqlc.arg(provider) AS TEXT)
  );

-- Each usage event counts for the account its session used when the event
-- happened; an event older than the session's first binding counts for that
-- first account. Days are UTC calendar days. A non-empty session_id limits the
-- sum to that session's events (folded into deleted_session_account_usage
-- before the session is deleted).
-- name: AgentAccountUsageSince :many
SELECT
    CAST(COALESCE(
        (SELECT a.account_id FROM session_agent_accounts a
         WHERE a.session_id = b.session_id
           AND a.provider = CASE b.harness WHEN 'claude-code' THEN 'claude' ELSE 'codex' END
           AND a.bound_at <= e.created_at
         ORDER BY a.bound_at DESC LIMIT 1),
        (SELECT a.account_id FROM session_agent_accounts a
         WHERE a.session_id = b.session_id
           AND a.provider = CASE b.harness WHEN 'claude-code' THEN 'claude' ELSE 'codex' END
         ORDER BY a.bound_at ASC LIMIT 1),
        'device-' || CASE b.harness WHEN 'claude-code' THEN 'claude' ELSE 'codex' END
    ) AS TEXT) AS account_id,
    CAST(substr(e.created_at, 1, 10) AS TEXT) AS day,
    e.model_id,
    CAST(COALESCE(SUM(e.input_tokens), 0) AS INTEGER) AS input_tokens,
    CAST(COALESCE(SUM(e.cached_input_tokens), 0) AS INTEGER) AS cached_input_tokens,
    CAST(COALESCE(SUM(e.output_tokens), 0) AS INTEGER) AS output_tokens,
    CAST(COALESCE(SUM(e.estimated_cost_nanos), 0) AS INTEGER) AS estimated_cost_nanos
FROM model_usage_events e
JOIN usage_bindings b ON b.id = e.binding_id
WHERE e.created_at >= sqlc.arg(since)
  AND b.harness IN ('claude-code', 'codex')
  AND (CAST(sqlc.arg(session_id) AS TEXT) = '' OR b.session_id = CAST(sqlc.arg(session_id) AS TEXT))
GROUP BY 1, 2, 3
ORDER BY 2, 1, 3;

-- name: CreateAgentAccountOperation :exec
INSERT INTO agent_account_operations(id,account_id,provider,action,phase,outcome,reason_code,terminal_id,result_account_id,was_disabled,created_at,updated_at)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?);

-- name: UpdateAgentAccountOperation :exec
UPDATE agent_account_operations SET phase=?,outcome=?,reason_code=?,result_account_id=?,updated_at=? WHERE id=?;

-- name: GetAgentAccountOperation :one
SELECT * FROM agent_account_operations WHERE id=?;

-- name: ListAgentAccountOperations :many
SELECT * FROM agent_account_operations ORDER BY created_at,id;

-- name: DisableAgentAccount :exec
UPDATE agent_accounts SET disabled_at=?,lifecycle_operation_id=? WHERE id=?;

-- name: EnableAgentAccount :exec
UPDATE agent_accounts SET disabled_at=NULL WHERE id=? AND retired_at IS NULL;

-- name: UpsertAgentAccountLogin :exec
INSERT INTO agent_accounts(id,provider,home,email,plan,created_at,profile_kind,disabled_at,lifecycle_operation_id,kind,key_hint,label,color)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(id) DO UPDATE SET email=excluded.email,plan=excluded.plan,disabled_at=excluded.disabled_at,lifecycle_operation_id=excluded.lifecycle_operation_id
WHERE agent_accounts.retired_at IS NULL;

-- name: GetSessionAgentAccountBinding :one
SELECT account_id,provider,resolution_source,bound_at FROM session_agent_accounts
WHERE session_id=? AND provider=? ORDER BY bound_at DESC LIMIT 1;

-- name: BindReviewerAgentAccount :exec
INSERT INTO reviewer_agent_accounts(review_id,provider,account_id,resolution_source,bound_at)
VALUES (?,?,?,?,?) ON CONFLICT(review_id,provider) DO NOTHING;

-- name: GetReviewerAgentAccount :one
SELECT account_id,provider,resolution_source FROM reviewer_agent_accounts WHERE review_id=? AND provider=?;

-- name: GetOpenReviewerAccountUse :one
SELECT review_id, session_id, harness FROM (
SELECT r.id AS review_id,r.session_id,r.harness,r.created_at
FROM reviewer_agent_accounts AS a JOIN review AS r ON r.id=a.review_id
WHERE a.account_id=sqlc.arg(account_id) AND r.is_archived=0
  AND (r.reviewer_activity_state<>'exited'
       OR EXISTS (
           SELECT 1 FROM review_run AS pass WHERE pass.review_id=r.id
           AND (pass.status IN ('launching','running','cancelling')
                OR (pass.status='queued' AND pass.launch_id=r.reviewer_launch_id
                    AND pass.launch_id<>'' AND pass.launching_at IS NOT NULL)
                OR (pass.status='failed' AND pass.failure_reason IN ('never_started','timed_out','cancel_unconfirmed')
                    AND pass.launch_id=r.reviewer_launch_id AND pass.launch_id<>'' AND r.reviewer_handle_id<>''))
       ))
UNION
SELECT s.review_id, s.session_id, s.harness, CAST('' AS TIMESTAMP)
FROM reviewer_stop_accounts AS a JOIN reviewer_stop_receipts AS s USING (review_id, launch_id)
WHERE a.account_id=sqlc.arg(account_id)
)
ORDER BY created_at, review_id LIMIT 1;

-- Current bindings are owners; older receipts remain historical attribution.
-- Launching and cancelling passes own their profile before native activity
-- confirms the new state. A queued pass needs an exact launch reservation.
-- Failed passes whose exact runtime still needs cleanup retain ownership.
-- Transition targets are owners before a binding is committed. No profile path
-- or provider output is part of this local-only projection.
-- A committed target is owned by its current session binding, never by a
-- historical source receipt. Uncommitted/terminated targets retain an owner
-- until recovery positively settles their runtime receipt.
-- name: ListAgentAccountUsageOwners :many
SELECT 'session' AS owner_kind, CAST(COALESCE(s.project_id,'') AS TEXT) AS project_id, s.id AS session_id, s.display_name AS session_name,
       CAST('' AS TEXT) AS review_id, CAST('' AS TEXT) AS pr_url, s.harness,
       CAST('' AS TEXT) AS transition_id,
       CAST(s.is_terminated=0 AND (s.activity_state<>'exited' OR s.provision_state='provisioning') AS INTEGER) AS blocking
FROM session_agent_accounts AS a JOIN sessions AS s ON s.id=a.session_id
WHERE a.account_id=sqlc.arg(account_id)
  AND a.bound_at=(SELECT MAX(b.bound_at) FROM session_agent_accounts AS b WHERE b.session_id=a.session_id AND b.provider=a.provider)
UNION ALL
SELECT 'reviewer', CAST(COALESCE(s.project_id,'') AS TEXT), s.id, s.display_name, r.id, r.pr_url, r.harness, '',
       CAST(r.is_archived=0 AND (r.reviewer_activity_state<>'exited'
         OR EXISTS (
           SELECT 1 FROM review_run AS pass WHERE pass.review_id=r.id
           AND (pass.status IN ('launching','running','cancelling')
                OR (pass.status='queued' AND pass.launch_id=r.reviewer_launch_id
                    AND pass.launch_id<>'' AND pass.launching_at IS NOT NULL)
                OR (pass.status='failed' AND pass.failure_reason IN ('never_started','timed_out','cancel_unconfirmed')
                    AND pass.launch_id=r.reviewer_launch_id AND pass.launch_id<>'' AND r.reviewer_handle_id<>''))
       )) AS INTEGER)
FROM reviewer_agent_accounts AS a JOIN review AS r ON r.id=a.review_id JOIN sessions AS s ON s.id=r.session_id
WHERE a.account_id=sqlc.arg(account_id)
  AND NOT EXISTS (
    SELECT 1 FROM reviewer_stop_accounts AS stop
    WHERE stop.account_id=a.account_id AND stop.review_id=r.id
  )
UNION ALL
SELECT 'reviewer', CAST(COALESCE(s.project_id,'') AS TEXT), s.session_id,
       CAST(COALESCE(worker.display_name,'') AS TEXT), s.review_id,
       CAST(COALESCE(r.pr_url,'') AS TEXT), s.harness, '', 1
FROM reviewer_stop_accounts AS a JOIN reviewer_stop_receipts AS s USING (review_id, launch_id)
LEFT JOIN sessions AS worker ON worker.id=s.session_id
LEFT JOIN review AS r ON r.id=s.review_id
WHERE a.account_id=sqlc.arg(account_id)
GROUP BY s.review_id
UNION ALL
SELECT 'transition', CAST(COALESCE(s.project_id,'') AS TEXT), s.id, s.display_name, '', '', s.harness, t.id, 1
FROM session_interface_transitions AS t JOIN sessions AS s ON s.id=t.session_id
WHERE ((t.source_account_id=sqlc.arg(account_id) OR t.target_account_id=sqlc.arg(account_id))
       AND t.phase NOT IN ('completed','failed','cancelled','recovery_required'))
   OR (t.target_account_id=sqlc.arg(account_id) AND t.id IN (
       SELECT id FROM account_transition_recovery_evidence
       WHERE retire_without_stop=0 AND current_target=0))
ORDER BY owner_kind, session_id, review_id, transition_id;

-- name: DeletedSessionAccountUsageSince :many
SELECT account_id, day, model_id, input_tokens, cached_input_tokens, output_tokens, estimated_cost_nanos
FROM deleted_session_account_usage
WHERE day >= CAST(sqlc.arg(since_day) AS TEXT)
ORDER BY day, account_id, model_id;

-- name: AddDeletedSessionAccountUsage :exec
INSERT INTO deleted_session_account_usage (
    account_id, day, model_id, input_tokens, cached_input_tokens, output_tokens, estimated_cost_nanos
) VALUES (
    sqlc.arg(account_id), sqlc.arg(day), sqlc.arg(model_id), sqlc.arg(input_tokens),
    sqlc.arg(cached_input_tokens), sqlc.arg(output_tokens), sqlc.arg(estimated_cost_nanos)
)
ON CONFLICT (account_id, day, model_id) DO UPDATE SET
    input_tokens = input_tokens + excluded.input_tokens,
    cached_input_tokens = cached_input_tokens + excluded.cached_input_tokens,
    output_tokens = output_tokens + excluded.output_tokens,
    estimated_cost_nanos = estimated_cost_nanos + excluded.estimated_cost_nanos;
