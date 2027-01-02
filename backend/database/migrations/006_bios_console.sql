ALTER TABLE server_cache ADD COLUMN bios_fetched_at INTEGER;
ALTER TABLE server_cache ADD COLUMN bios_registry_fetched_at INTEGER;
ALTER TABLE server_cache ADD COLUMN bios_generation INTEGER NOT NULL DEFAULT 0;

CREATE TABLE console_host_keys (
    server_id   TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    host        TEXT NOT NULL,
    fingerprint TEXT NOT NULL,
    PRIMARY KEY (server_id, host)
);
