package database

import (
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
)

func TestUpgradePreservesExistingCacheAndJobAndAddsHostKeyStorage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	legacy, err := sqlx.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	if _, err := legacy.Exec(`CREATE TABLE schema_migrations (name TEXT PRIMARY KEY, applied_at DATETIME DEFAULT CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"001_initial.sql", "002_jobs.sql", "004_vnc.sql", "005_notifications.sql"} {
		script, err := migrations.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := legacy.Exec(string(script)); err != nil {
			t.Fatal(err)
		}
		if _, err := legacy.Exec(`INSERT INTO schema_migrations (name) VALUES (?)`, name); err != nil {
			t.Fatal(err)
		}
	}
	for _, query := range []string{
		`INSERT INTO servers (id, name, hostname, username, password) VALUES ('old','fixture','fixture.invalid','fixture','fixture')`,
		`INSERT INTO server_cache (server_id, status, bios_json) VALUES ('old','online','{"fixture":true}')`,
		`UPDATE server_cache SET system_json='{"Status":{"Health":"Critical"}}' WHERE server_id='old'`,
		`INSERT INTO notification_dedup VALUES ('old','server_offline',CURRENT_TIMESTAMP),('old','health_critical',CURRENT_TIMESTAMP)`,
		`INSERT INTO jobs (id, server_id, type, status, payload, result)
		 VALUES ('dismissed','old','firmware_update','failed','{"catalog_path":"old/bios.exe"}',
		 'Upload outcome unknown. Dismissed locally. The iDRAC queue was not changed.')`,
		`INSERT INTO jobs (id, server_id, type, status, idrac_job_id) VALUES ('job','old','firmware_update','running','JID_staged')`,
		`INSERT INTO jobs (id, server_id, type, status, payload, result) VALUES
		 ('gateway','old','firmware_update','failed','{"catalog_path":"old/gateway.exe"}','upload firmware: upload failed (502): Bad Gateway'),
		 ('timeout','old','firmware_update','failed','{"catalog_path":"timeout.exe"}','upload firmware: upload failed (408): Request Timeout'),
		 ('lost','old','firmware_update','failed','{"catalog_path":"lost.exe"}','upload firmware: Post "https://fixture.invalid": EOF'),
		 ('missing','old','firmware_update','failed','{"catalog_path":"missing.exe"}','upload firmware: no Location header in firmware upload response'),
		 ('stopped','old','firmware_update','failed','{"catalog_path":"stopped.exe"}','appliance stopped while this firmware job was running; inspect the iDRAC job queue before retrying'),
		 ('running','old','firmware_update','running','{"catalog_path":"running.exe"}',NULL),
		 ('download','old','firmware_update','failed','{"catalog_path":"download.exe"}','download DUP: download failed: 502'),
		 ('rejected','old','firmware_update','failed','{"catalog_path":"rejected.exe"}','upload firmware: upload failed (400): Bad Request')`,
	} {
		if _, err := legacy.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"relapse", "ongoing", "healthy", "warning"} {
		if _, err := legacy.Exec("INSERT INTO servers (id,name,hostname,username,password) VALUES (?, 'fixture',?,'fixture','fixture')", id, id); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []struct {
		id, status, health, event string
		seen                      time.Time
	}{
		{"relapse", "offline", "OK", "server_offline", time.Date(2026, 1, 1, 15, 0, 0, 0, time.FixedZone("CET", 3600))},
		{"ongoing", "offline", "OK", "server_offline", time.Date(2026, 1, 1, 13, 30, 0, 0, time.FixedZone("CET", 3600))},
		{"healthy", "online", "OK", "health_critical", time.Time{}},
		{"warning", "online", "Warning", "health_critical", time.Time{}},
	} {
		if _, err := legacy.Exec(`INSERT INTO server_cache(server_id,status,last_seen,system_json) VALUES (?,?,?,json_object('Status',json_object('Health',?)))`, row.id, row.status, row.seen, row.health); err != nil {
			t.Fatal(err)
		}
		if _, err := legacy.Exec("INSERT INTO notification_dedup VALUES (?,?,'2026-01-01 13:00:00')", row.id, row.event); err != nil {
			t.Fatal(err)
		}
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var preserved []string
	if err := db.Select(&preserved, "SELECT server_id||':'||event FROM notification_dedup ORDER BY server_id"); err != nil || !reflect.DeepEqual(preserved, []string{"old:health_critical", "ongoing:server_offline"}) {
		t.Fatalf("migration must release the recovered outage and retain the current critical alert: %v, %v", preserved, err)
	}
	var previous string
	if err := db.Get(&previous, "SELECT job_id FROM firmware_retries WHERE server_id='old' AND catalog_path='old/bios.exe'"); err != nil || previous != "dismissed" {
		t.Fatalf("legacy dismissal lost: %q, %v", previous, err)
	}
	for _, id := range []string{"gateway", "timeout", "lost", "missing", "stopped", "running"} {
		var required *FirmwareRetryRequired
		err := CheckFirmwareRetry(t.Context(), db, "old", id+".exe", "")
		if !errors.As(err, &required) || required.JobID != id {
			t.Errorf("%s: expected confirmation for legacy attempt, got %v", id, err)
		}
	}
	for _, id := range []string{"download", "rejected"} {
		if err := CheckFirmwareRetry(t.Context(), db, "old", id+".exe", ""); err != nil {
			t.Errorf("%s: unexpected confirmation: %v", id, err)
		}
	}
	var tlsVerify bool
	if err := db.Get(&tlsVerify, `SELECT tls_verify FROM servers WHERE id='old'`); err != nil || tlsVerify {
		t.Fatalf("legacy TLS setting changed: verify=%v, %v", tlsVerify, err)
	}
	var bios string
	var fetched *int64
	if err := db.QueryRow(`SELECT bios_json, bios_fetched_at FROM server_cache LEFT JOIN bios_cache_metadata USING (server_id) WHERE server_id='old'`).Scan(&bios, &fetched); err != nil ||
		bios != `{"fixture":true}` || fetched != nil {
		t.Fatalf("migration did not preserve legacy BIOS data as expired, %v", err)
	}
	var status, idrac string
	if err := db.QueryRow(`SELECT status, idrac_job_id FROM jobs WHERE id='job'`).Scan(&status, &idrac); err != nil ||
		status != "running" || idrac != "JID_staged" {
		t.Fatalf("migration changed existing staged job, %v", err)
	}
	if _, err := db.Exec(`INSERT INTO console_host_keys VALUES ('old','fixture.invalid:22','fixture','ssh-ed25519')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM servers WHERE id='old'`); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.Get(&count, `SELECT COUNT(*) FROM console_host_keys`); err != nil || count != 0 {
		t.Fatalf("deleting server left a host key row: count=%d, %v", count, err)
	}
}

func TestMigrationKeepsLegacyServerCacheSelectStarShape(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "rollback.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT * FROM server_cache")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Fields("server_id system_json thermal_json power_json firmware_json storage_json bios_json bios_registry_json virtualmedia_json last_seen status")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("legacy SELECT * expects %v, got %v", want, got)
	}
}
