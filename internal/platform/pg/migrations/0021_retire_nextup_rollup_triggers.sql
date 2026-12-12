-- ============================================================================
-- Goby Clean-Room PostgreSQL 17 Schema — Move NextUp & Container Rollup
-- Maintenance From PL/pgSQL Triggers to Go core/playstate (v21)
-- ============================================================================
-- Retires the 820-line statement-level PL/pgSQL triggers on user_item_state
-- (installed in v14). Transactional maintenance of user_container_state now
-- lives exclusively in Go (internal/core/playstate and core/catalog
-- identity_graph), eliminating all trigger overhead on high-frequency
-- playback heartbeat flushes (UpsertProgressBatch).
-- ============================================================================

DROP TRIGGER IF EXISTS user_item_state_container_ins_trg ON user_item_state;
DROP TRIGGER IF EXISTS user_item_state_container_del_trg ON user_item_state;
DROP TRIGGER IF EXISTS user_item_state_container_upd_trg ON user_item_state;

DROP FUNCTION IF EXISTS goby_user_container_state_ins();
DROP FUNCTION IF EXISTS goby_user_container_state_del();
DROP FUNCTION IF EXISTS goby_user_container_state_upd();
