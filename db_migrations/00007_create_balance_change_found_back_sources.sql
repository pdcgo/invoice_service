-- +goose Up
-- +goose StatementBegin
-- A found-back credit is its own kind of cause, not a variant of a problem charge, so
-- it gets its own table rather than half-NULL columns on balance_change_broken_sources.
--
-- problem_tx_id is the PROBLEM transaction whose debt the credit settles. It carries the
-- same value the matching broken source row does, and outstanding exposure is computed by
-- summing both tables on it — a credit that lost this id could never be netted off.
--
-- recovery_tx_id / recovery_tx_item_id are the adjustment-in transaction and line the
-- legacy resolution created. Note the asymmetry with broken_sources.tx_item_id: a charge
-- knows the problem line it came from, a credit cannot — the resolution builds fresh
-- inbound items and drops the link to inv_item_problems, and the credit is drawn per
-- problem transaction anyway. The recovery's own line is knowable, so that is what a
-- credit records.
CREATE TABLE balance_change_found_back_sources (
    balance_change_log_id BIGINT      PRIMARY KEY,
    problem_tx_id         BIGINT      NOT NULL,
    recovery_tx_id        BIGINT      NOT NULL,
    recovery_tx_item_id   BIGINT,
    team_id               BIGINT      NOT NULL,
    warehouse_id          BIGINT      NOT NULL,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT fk_balance_change_found_back_sources_log
        FOREIGN KEY (balance_change_log_id) REFERENCES balance_change_logs (id)
);
CREATE INDEX idx_balance_change_found_back_sources_problem   ON balance_change_found_back_sources (problem_tx_id);
CREATE INDEX idx_balance_change_found_back_sources_recovery  ON balance_change_found_back_sources (recovery_tx_id);
CREATE INDEX idx_balance_change_found_back_sources_warehouse ON balance_change_found_back_sources (warehouse_id, created_at);
CREATE INDEX idx_balance_change_found_back_sources_team      ON balance_change_found_back_sources (team_id, created_at);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS balance_change_found_back_sources;
-- +goose StatementEnd