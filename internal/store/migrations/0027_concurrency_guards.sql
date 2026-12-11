-- Concurrency guards that need the database itself, not a check a
-- second connection can slip past.
--
-- One undecided extension request per recipient row. Databases that
-- already hold duplicates keep every record: the earliest undecided
-- request stays undecided, later ones are closed as rejected with a
-- note saying why (never deleted, and their requested date and
-- reason stay readable), and an audit row records the migration's
-- hand in it.
INSERT INTO audit_log (actor_user_id, action, entity_type, entity_id, detail)
SELECT NULL, 'case.extension_duplicate_closed', 'case', e.case_id,
       '未決の期限延長依頼が重複していたため、最も古い依頼を残して後の依頼を移行時に閉じました（依頼の記録自体は残っています）'
FROM extension_requests e
WHERE e.status = 'requested'
  AND EXISTS (SELECT 1 FROM extension_requests o
              WHERE o.case_recipient_id = e.case_recipient_id
                AND o.status = 'requested' AND o.id < e.id);

UPDATE extension_requests
SET status = 'rejected',
    decision_note = CASE WHEN decision_note = '' THEN '' ELSE decision_note || '／' END
        || '未決の依頼が重複していたため、最も古い依頼を残して移行時に閉じました',
    decided_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now')
WHERE status = 'requested'
  AND EXISTS (SELECT 1 FROM extension_requests o
              WHERE o.case_recipient_id = extension_requests.case_recipient_id
                AND o.status = 'requested' AND o.id < extension_requests.id);

CREATE UNIQUE INDEX idx_extension_requests_one_pending
    ON extension_requests (case_recipient_id) WHERE status = 'requested';

-- One-time case-creation requests: the creation form carries a
-- random token, only its hash is stored, and a double click or a
-- retried POST lands on the case the first request made instead of
-- making a second one. Rows are pruned by age on later creations;
-- this is request bookkeeping, not ledger history (the case and its
-- audit row are).
CREATE TABLE case_creation_requests (
    user_id    INTEGER NOT NULL REFERENCES users (id),
    token_hash TEXT NOT NULL,
    case_id    INTEGER NOT NULL REFERENCES cases (id),
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    PRIMARY KEY (user_id, token_hash)
);
