-- Local history can be deleted. Keep the last uncertain attempt separately
-- so neither history cleanup nor a restart authorizes another upload.
CREATE TABLE firmware_retries (
    server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    catalog_path TEXT NOT NULL,
    job_id TEXT NOT NULL UNIQUE,
    PRIMARY KEY (server_id, catalog_path)
);

INSERT OR REPLACE INTO firmware_retries (server_id, catalog_path, job_id)
SELECT server_id, json_extract(payload, '$.catalog_path'), id FROM jobs
WHERE type='firmware_update' AND status='failed' AND idrac_job_id IS NULL
    AND result='Upload outcome unknown. Dismissed locally. The iDRAC queue was not changed.'
    AND json_valid(payload) AND json_extract(payload, '$.catalog_path') IS NOT NULL
ORDER BY finished_at;
