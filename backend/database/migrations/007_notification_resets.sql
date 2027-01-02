-- Recovery is durable even if the notification queue is lost at shutdown.
-- An older queued reset must never acknowledge a later recovery.
CREATE TABLE notification_resets (
    server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    event TEXT NOT NULL,
    reset_id TEXT NOT NULL,
    PRIMARY KEY (server_id, event)
);

-- Repair delivered alerts left behind by a restart on an older version.
DELETE FROM notification_dedup
WHERE (event='server_offline' AND server_id IN (
    SELECT server_id FROM server_cache WHERE status='online'
)) OR (event='health_critical' AND server_id IN (
    SELECT server_id FROM server_cache WHERE json_valid(system_json)
        AND json_extract(system_json, '$.Status.Health') IN ('OK', 'Warning')
));
