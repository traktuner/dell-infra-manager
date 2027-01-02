-- Local history can be deleted. Keep the last uncertain attempt separately
-- so neither history cleanup nor a restart authorizes another upload.
CREATE TABLE firmware_retries (
    server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    catalog_path TEXT NOT NULL,
    job_id TEXT NOT NULL UNIQUE,
    PRIMARY KEY (server_id, catalog_path)
);

-- Through v0.3.3 there was no upload journal. A running job may already
-- have sent bytes. Only explicit client rejections (except 408) are safe
-- to exclude among failures reported by UploadFirmware.
INSERT OR REPLACE INTO firmware_retries (server_id, catalog_path, job_id)
SELECT server_id, json_extract(payload, '$.catalog_path'), id FROM jobs
WHERE type='firmware_update' AND idrac_job_id IS NULL
    AND server_id IN (SELECT id FROM servers)
    AND (status='running' OR (status='failed' AND (
        result='Upload outcome unknown. Dismissed locally. The iDRAC queue was not changed.'
        OR result='appliance stopped while this firmware job was running; inspect the iDRAC job queue before retrying'
        OR (result GLOB 'upload firmware: *' AND (
            result NOT GLOB 'upload firmware: upload failed (4[0-9][0-9]):*'
            OR result GLOB 'upload firmware: upload failed (408):*'
        ))
    )))
    AND json_valid(payload) AND json_extract(payload, '$.catalog_path') IS NOT NULL
ORDER BY coalesce(finished_at, started_at, created_at), rowid;
