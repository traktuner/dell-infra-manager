package database

import (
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
func InvalidateBIOS(tx *sqlx.Tx, serverID string) error {
	_, err := tx.Exec(`UPDATE server_cache SET bios_json=NULL, bios_registry_json=NULL,
		bios_fetched_at=NULL, bios_registry_fetched_at=NULL, bios_generation=bios_generation+1
		WHERE server_id=?`, serverID)
	return err
}
