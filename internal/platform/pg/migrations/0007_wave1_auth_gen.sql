-- Wave 1 PR-C1: Monotonic per-user auth_gen replacing TTL-bound user/policy
-- revocation blacklists with exact monotonic authorization convergence.
ALTER TABLE users
    ADD COLUMN IF NOT EXISTS auth_gen BIGINT NOT NULL DEFAULT 1;
