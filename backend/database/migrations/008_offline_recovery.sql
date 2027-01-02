-- An offline cache can describe a second outage. A successful poll after
-- delivery proves the earlier outage ended. Keep unresolved outages quiet.
-- last_seen can be SQLite time or Go's "YYYY-MM-DD HH:MM:SS.s +HHMM ZONE".
WITH seen AS (
    SELECT server_id, last_seen,
           instr(substr(last_seen, 20), ' ') + 19 AS zone
    FROM server_cache WHERE status = 'offline' AND last_seen IS NOT NULL
)
DELETE FROM notification_dedup AS d
WHERE event = 'server_offline' AND EXISTS (
    SELECT 1 FROM seen WHERE seen.server_id = d.server_id
    AND coalesce(julianday(last_seen), julianday(
        substr(last_seen, 1, zone - 1) || substr(last_seen, zone + 1, 3) ||
        ':' || substr(last_seen, zone + 4, 2)
    )) > julianday(d.sent_at)
);
