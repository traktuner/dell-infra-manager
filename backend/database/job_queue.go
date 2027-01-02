package database

import (
	"context"
	"sync"

	"github.com/jmoiron/sqlx"
)

var busyJobQueues sync.Map

// TryLockJobQueue serializes application operations on an iDRAC job queue.
// Callers can report a conflict or retry later while a firmware upload is active.
func TryLockJobQueue(serverID string) (release func(), ok bool) {
	if _, busy := busyJobQueues.LoadOrStore(serverID, struct{}{}); busy {
		return nil, false
	}
	return func() { busyJobQueues.Delete(serverID) }, true
}

// InvalidateBIOS also prevents a fetch started before the job completed from
// refilling the cache with the old BIOS data.
func InvalidateBIOS(ctx context.Context, tx *sqlx.Tx, serverID string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE server_cache SET bios_json=NULL, bios_registry_json=NULL
		WHERE server_id=?`, serverID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO bios_cache_metadata (server_id, generation) VALUES (?, 1)
		ON CONFLICT(server_id) DO UPDATE SET bios_fetched_at=NULL, bios_registry_fetched_at=NULL,
		generation=generation+1`, serverID)
	return err
}
