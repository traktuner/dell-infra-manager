CREATE TABLE bios_cache_metadata (
    server_id                TEXT PRIMARY KEY NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    bios_fetched_at           INTEGER,
    bios_registry_fetched_at  INTEGER,
    generation               INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE console_host_keys (
    server_id   TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    host        TEXT NOT NULL,
    fingerprint TEXT NOT NULL,
    key_type    TEXT NOT NULL,
    PRIMARY KEY (server_id, host)
);

CREATE TABLE firmware_uploads (
    job_id            TEXT PRIMARY KEY NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
    previous_job_ids  TEXT NOT NULL,
    upload_started    INTEGER NOT NULL DEFAULT (unixepoch())
);
