-- Wave 3 PR-M4: Dynamic cluster peer leases for homogeneous HA discovery
-- without requiring static GOBY_PEER_URLS configuration.

CREATE TABLE IF NOT EXISTS cluster_nodes (
    node_id           TEXT PRIMARY KEY,
    internal_url      TEXT NOT NULL,
    last_heartbeat_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    lease_until       TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS cluster_nodes_lease_until_idx
    ON cluster_nodes (lease_until);
