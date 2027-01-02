package database

import (
	"context"
	"errors"
	"net/url"
	"path"
	"strings"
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

var ErrRetryMismatch = errors.New("retry confirmation does not match this package")

// FirmwareRetryRequired identifies the exact attempt that needs consent.
// A later attempt invalidates an earlier browser confirmation.
type FirmwareRetryRequired struct{ JobID string }

func (e *FirmwareRetryRequired) Error() string {
	return "An earlier upload of this package may have succeeded. Check the iDRAC job queue, Lifecycle Log and installed version before retrying on this server individually."
}

func CheckFirmwareRetry(ctx context.Context, db *sqlx.DB, serverID, catalogPath, confirmed string) error {
	rows, err := db.QueryContext(ctx, `SELECT catalog_path, job_id FROM firmware_retries
		WHERE server_id=? ORDER BY rowid DESC`, serverID)
	if err != nil {
		return err
	}
	defer rows.Close()
	// A catalog refresh can move the same DUP to another directory.
	filename := func(s string) string {
		decoded, err := url.PathUnescape(strings.TrimSpace(s))
		if err != nil {
			return s
		}
		return path.Base(decoded)
	}
	for rows.Next() {
		var prior, id string
		if err := rows.Scan(&prior, &id); err != nil {
			return err
		}
		if strings.EqualFold(filename(prior), filename(catalogPath)) {
			if confirmed != id {
				return &FirmwareRetryRequired{JobID: id}
			}
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if confirmed != "" {
		return ErrRetryMismatch
	}
	return nil
}
