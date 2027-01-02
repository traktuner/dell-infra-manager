package api

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dell-infra-manager/backend/database"
	"github.com/dell-infra-manager/backend/redfish"
	"github.com/gin-gonic/gin"
)

func TestEnqueueFirmwareUpdateDeduplicatesActivePackage(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
		INSERT INTO servers (id, name, hostname, username, password)
		VALUES ('server-1', 'Server 1', 'idrac.example', 'root', 'encrypted')`); err != nil {
		t.Fatal(err)
	}

	h := &FirmwareHandler{db: db}
	req := firmwareUpdateRequest{Component: "BIOS", CatalogPath: "FOLDER/bios.EXE", Version: "2.0"}
	first, err := h.enqueueFirmwareUpdate(t.Context(), "server-1", req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.enqueueFirmwareUpdate(t.Context(), "server-1", req); !errors.Is(err, errFirmwareAlreadyQueued) {
		t.Fatalf("expected duplicate error, got %v", err)
	}
	if _, err := db.Exec(`UPDATE jobs SET status='done' WHERE id=?`, first); err != nil {
		t.Fatal(err)
	}
	if _, err := h.enqueueFirmwareUpdate(t.Context(), "server-1", req); err != nil {
		t.Fatalf("completed package must not block a later update: %v", err)
	}
}

func TestOnlyIndividualFirmwareRequestCanConfirmDismissedAttempt(t *testing.T) {
	db, _ := testRouter(t, false, "https://127.0.0.1:443")
	mustExec(t, db, `UPDATE server_cache SET system_json='{"Model":"R740"}',
		firmware_json='[{"Id":"Installed-BIOS","Name":"BIOS","Version":"1.0","SoftwareId":"159","Updateable":true}]'`)
	mustExec(t, db, `INSERT INTO firmware_retries VALUES ('test','old/BIOS.exe','attempt')`)
	file := filepath.Join(t.TempDir(), "catalog")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	h := &FirmwareHandler{db: db, hub: NewHub(), catalogPath: file, catalogTime: info.ModTime(), catalog: []redfish.CatalogComponent{
		{Path: "new/bios.EXE", Version: "2.0", ComponentIDs: []string{"159"}, SupportedModels: []string{"R740"}},
	}}
	router := gin.New()
	router.POST("/:id", h.QueueUpdate)
	router.POST("/bulk", h.BulkQueueUpdate)
	post := func(id, confirm string, want int) string {
		t.Helper()
		body := fmt.Sprintf(`{"component":"BIOS","server_ids":["test"],"catalog_path":"new/bios.EXE","confirm_retry_of":%q}`, confirm)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest("POST", "/"+id, strings.NewReader(body)))
		if rec.Code != want {
			t.Fatalf("status %d want %d %s", rec.Code, want, rec.Body)
		}
		return rec.Body.String()
	}
	if got := post("bulk", "attempt", 202); !strings.Contains(got, `"ok":false`) || !strings.Contains(got, "individually") {
		t.Fatal(got)
	}
	for _, confirm := range []string{"", "stale"} {
		if got := post("test", confirm, 409); !strings.Contains(got, `"retry_of":"attempt"`) || !strings.Contains(got, "Lifecycle Log") {
			t.Fatal(got)
		}
	}
	post("test", "attempt", 202)
	var proof string
	if err := db.Get(&proof, `SELECT json_extract(payload,'$.confirm_retry_of') FROM jobs`); err != nil || proof != "attempt" {
		t.Fatalf("confirmation %q err=%v", proof, err)
	}
}
