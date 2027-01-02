package worker

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dell-infra-manager/backend/api"
	"github.com/dell-infra-manager/backend/config"
	"github.com/dell-infra-manager/backend/crypto"
	"github.com/dell-infra-manager/backend/database"
	"github.com/dell-infra-manager/backend/models"
	"github.com/dell-infra-manager/backend/redfish"
)

type recordingNotifier struct {
	events []string
}

func (n *recordingNotifier) LoadSettings() (*models.NotificationSettings, error) {
	return &models.NotificationSettings{}, nil
}

func (n *recordingNotifier) Send(event, serverID, _, _ string) {
	n.events = append(n.events, event+":"+serverID)
}

func (n *recordingNotifier) SendAsync(event, serverID, subject, body string) {
	n.Send(event, serverID, subject, body)
}

func (n *recordingNotifier) ClearDedup(context.Context, string, string, string) {}

func newTestPool(t *testing.T) (*Pool, *recordingNotifier) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "worker.db")
	db, err := database.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	notifier := &recordingNotifier{}
	pool := New(db, api.NewHub(), &config.Config{Database: config.DatabaseConfig{Path: dbPath}}, notifier)
	workerExec(t, pool, `INSERT INTO servers (id, name, hostname, username, password)
		VALUES ('test','fixture','127.0.0.1','fixture','fixture')`)
	workerExec(t, pool, `INSERT INTO server_cache (server_id, status) VALUES ('test','online')`)
	return pool, notifier
}

func workerExec(t *testing.T, pool *Pool, stmt string, args ...any) {
	t.Helper()
	if _, err := pool.db.Exec(stmt, args...); err != nil {
		t.Fatal(err)
	}
}

func redfishFixture(t *testing.T, handler http.HandlerFunc) *redfish.Client {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	host, rawPort, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil {
		t.Fatal(err)
	}
	return redfish.NewClient(host, port, "fixture", "fixture", false)
}

func TestSystemPollDebouncesOfflineAndAlertsOnCriticalTransitions(t *testing.T) {
	pool, notifier := newTestPool(t)
	var calls atomic.Int32
	var response atomic.Value
	response.Store("OK")
	client := redfishFixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/redfish/v1/Systems/System.Embedded.1":
			health := response.Load().(string)
			if health == "offline" {
				w.WriteHeader(503)
				return
			}
			_, _ = fmt.Fprintf(w, `{"PowerState":"On","Status":{"Health":%q}}`, health)
		case "/redfish/v1/Systems/System.Embedded.1/Memory":
			_, _ = io.WriteString(w, `{"Members":[{"@odata.id":"/redfish/v1/Memory/slot1"}]}`)
		case "/redfish/v1/Memory/slot1":
			_, _ = io.WriteString(w, `{"MemoryDeviceType":"DDR4","OperatingSpeedMhz":2933,"Status":{"State":"Enabled"}}`)
		case "/redfish/v1/Systems/System.Embedded.1/Processors":
			_, _ = io.WriteString(w, `{"Members":[{"@odata.id":"/redfish/v1/Processors/cpu1"}]}`)
		case "/redfish/v1/Processors/cpu1":
			_, _ = io.WriteString(w, `{"TotalCores":8,"TotalThreads":16}`)
		default:
			t.Error("unexpected Redfish request")
			http.NotFound(w, r)
		}
	})
	var state systemPollState
	poll := func(health, wantStatus string) {
		t.Helper()
		response.Store(health)
		pool.pollSystem(t.Context(), client, "test", "fixture", &state)
		got, err := pool.previousStatus("test")
		if err != nil || got != wantStatus {
			t.Fatalf("health %s: status=%q want %q (%v)", health, got, wantStatus, err)
		}
	}
	poll("OK", "online")
	if got := calls.Load(); got != 5 {
		t.Fatalf("initial poll fetched %d resources, want 5", got)
	}
	poll("Critical", "online")
	if got := calls.Load(); got != 6 {
		t.Fatalf("second poll fetched %d resources, want 1 additional request", got-5)
	}
	var system string
	if err := pool.db.Get(&system, `SELECT system_json FROM server_cache WHERE server_id='test'`); err != nil ||
		!strings.Contains(system, `"MemoryType":"DDR4"`) || !strings.Contains(system, `"CoresPerCPU":8`) {
		t.Fatal("cached hardware disappeared from system details")
	}
	poll("Critical", "online")
	poll("offline", "online")
	poll("Critical", "online")
	poll("offline", "online")
	poll("offline", "online")
	poll("offline", "offline")
	poll("offline", "offline")
	poll("Critical", "online")
	poll("OK", "online")
	poll("Critical", "online")
	if got := strings.Join(notifier.events, " "); got != "health_critical:test health_critical:test health_critical:test server_offline:test server_offline:test health_critical:test health_critical:test" {
		t.Fatalf("unexpected alert sequence %q", got)
	}
}

func TestRecoveryKeepsStagedJobsAndPollerFinishesTerminalJobs(t *testing.T) {
	pool, notifier := newTestPool(t)
	workerExec(t, pool, `UPDATE server_cache SET bios_json='{}', bios_registry_json='{}'`)
	for id, location := range map[string]any{
		"incomplete":  nil,
		"staged":      "/redfish/v1/TaskService/Tasks/JID_scheduled",
		"errors":      "/redfish/v1/TaskService/Tasks/JID_errors",
		"reboot":      "/redfish/v1/TaskService/Tasks/JID_reboot",
		"gone":        "/redfish/v1/TaskService/Tasks/JID_gone",
		"completed":   "/redfish/v1/TaskService/Tasks/JID_completed",
		"temporary":   "/redfish/v1/TaskService/Tasks/JID_temporary",
		"interrupted": "/redfish/v1/TaskService/Tasks/JID_interrupted",
	} {
		workerExec(t, pool, `INSERT INTO jobs (id,server_id,type,status,idrac_job_id)
			VALUES (?, 'test', 'firmware_update','running',?)`, id, location)
	}
	pool.recoverInterruptedFirmwareJobs()
	checkStatus := func(id string, want models.JobStatus) {
		t.Helper()
		var status models.JobStatus
		if err := pool.db.Get(&status, "SELECT status FROM jobs WHERE id=?", id); err != nil || status != want {
			t.Fatalf("job %s: status %q want %q, %v", id, status, want, err)
		}
	}
	checkStatus("incomplete", models.JobStatusFailed)
	checkStatus("staged", models.JobStatusRunning)
	client := redfishFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case "Jobs":
			_, _ = io.WriteString(w, `{"Members":[],"Members@odata.count":0}`)
		case "JID_errors":
			_, _ = io.WriteString(w, `{"Id":"JID_errors","JobState":"CompletedWithErrors"}`)
		case "JID_reboot":
			_, _ = io.WriteString(w, `{"Id":"JID_reboot","JobState":"RebootFailed"}`)
		case "JID_completed":
			_, _ = io.WriteString(w, `{"Id":"JID_completed","JobState":"Completed"}`)
		case "JID_scheduled":
			_, _ = io.WriteString(w, `{"Id":"JID_scheduled","JobState":"Scheduled"}`)
		case "JID_temporary":
			w.WriteHeader(503)
		case "JID_interrupted":
			_, _ = io.WriteString(w, `{"Id":"JID_interrupted","JobState":"Interrupted"}`)
		default:
			http.NotFound(w, r)
		}
	})
	var misses map[string]int
	for range 3 {
		misses = pool.checkJobs(t.Context(), client, "test", misses)
	}
	for _, id := range []string{"errors", "reboot", "gone"} {
		checkStatus(id, models.JobStatusFailed)
	}
	checkStatus("completed", models.JobStatusDone)
	checkStatus("staged", models.JobStatusRunning)
	checkStatus("temporary", models.JobStatusRunning)
	checkStatus("interrupted", models.JobStatusRunning)
	if len(notifier.events) != 3 {
		t.Fatalf("expected 3 failure alerts, got %d", len(notifier.events))
	}
	var bios, registry *string
	err := pool.db.QueryRow("SELECT bios_json, bios_registry_json FROM server_cache").Scan(&bios, &registry)
	if err != nil || bios != nil || registry != nil {
		t.Fatalf("job completion did not invalidate both BIOS caches, %v", err)
	}
}

func TestFirmwareDownloadErrorIsPersistedAndAnnounced(t *testing.T) {
	pool, notifier := newTestPool(t)
	if err := crypto.Init(filepath.Join(t.TempDir(), "test.key"), ""); err != nil {
		t.Fatal(err)
	}
	password, err := crypto.Encrypt("fixture")
	if err != nil {
		t.Fatal(err)
	}
	workerExec(t, pool, `UPDATE servers SET password=? WHERE id='test'`, password)
	// Invalid paths fail validation locally before an HTTP request is made.
	const payload = `{"catalog_path":"../fixture"}`
	workerExec(t, pool, `INSERT INTO jobs (id,server_id,type,status,payload)
		VALUES ('broken','test','firmware_update','running',?)`, payload)
	job := models.Job{ID: "broken", ServerID: "test", Payload: payload}
	pool.executeFirmwareJob(t.Context(), job)
	var status string
	if err := pool.db.Get(&status, "SELECT status FROM jobs WHERE id='broken'"); err != nil || status != "failed" {
		t.Fatalf("failure status %q, %v", status, err)
	}
	found := false
	for len(pool.hub.Broadcast) > 0 {
		event := <-pool.hub.Broadcast
		data := event.Data.(map[string]any)
		if event.Type == "job_update" && event.ServerID == "test" && data["status"] == "Failed" &&
			data["finished"] == true && strings.Contains(data["message"].(string), "download DUP") {
			found = true
		}
	}
	if !found {
		t.Fatal("firmware failure did not emit an event")
	}
	if len(notifier.events) != 1 || notifier.events[0] != "job_failed:broken" {
		t.Fatal("firmware failure did not enqueue an alert")
	}
}

func TestCatalogRevalidatesEvenWhenCachedCopyIsRecent(t *testing.T) {
	pool, _ := newTestPool(t)
	path := filepath.Join(t.TempDir(), "Catalog.xml.gz")
	mtime := time.Now().Add(-23 * time.Hour).Truncate(time.Second)
	if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	var requested atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested.Store(true)
		if got := r.Header.Get("If-Modified-Since"); got != mtime.UTC().Format(http.TimeFormat) {
			t.Errorf("conditional header %q; want cached modification time", got)
		}
		w.WriteHeader(http.StatusNotModified)
	}))
	defer srv.Close()
	pool.cfg.Dell = config.DellConfig{CatalogURL: srv.URL, CachePath: path}
	pool.maybeDownloadCatalog(t.Context())
	if !requested.Load() {
		t.Fatal("recent catalog was skipped")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "fixture" {
		t.Fatal("not-modified response should preserve the cached file")
	}
}

func TestFirmwareStartupRemovesOnlyAbandonedDownloadFiles(t *testing.T) {
	pool, _ := newTestPool(t)
	dir := filepath.Dir(pool.cfg.Database.Path)
	stale, keep := filepath.Join(dir, ".firmware-1.dup"), filepath.Join(dir, "different.dup")
	for _, name := range []string{stale, keep} {
		if err := os.WriteFile(name, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	keepDir := filepath.Join(dir, ".firmware-dir.dup")
	if err := os.Mkdir(keepDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	pool.firmwareJobWorker(ctx)
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("temporary download was not removed: %v", err)
	}
	for _, name := range []string{keep, keepDir, pool.cfg.Database.Path} {
		if _, err := os.Stat(name); err != nil {
			t.Fatal("startup cleanup removed unrelated data")
		}
	}
}

func TestServerWorkerCancelsBlockedInitialPolls(t *testing.T) {
	pool, _ := newTestPool(t)
	if err := crypto.Init(filepath.Join(t.TempDir(), "test.key"), ""); err != nil {
		t.Fatal(err)
	}
	password, err := crypto.Encrypt("fixture")
	if err != nil {
		t.Fatal(err)
	}

	started := make(chan string, 8)
	unblock := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		started <- r.URL.Path
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	defer srv.Close()
	defer close(unblock)
	host, rawPort, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil {
		t.Fatal(err)
	}
	pool.cfg.Polling = config.PollingConfig{
		SystemIntervalSeconds: 30, ThermalIntervalSeconds: 60, PowerIntervalSeconds: 30,
		FirmwareIntervalHours: 6, StorageIntervalMinutes: 10, JobQueueIntervalSeconds: 15,
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		pool.serverWorker(ctx, models.Server{ID: "test", Name: "fixture", Hostname: host, Port: port, Password: password})
	}()
	timeout := time.NewTimer(4 * time.Second)
	defer timeout.Stop()
	for range 5 {
		select {
		case path := <-started:
			if strings.Contains(path, "/SSE") {
				t.Fatal("poller opened the unused event stream")
			}
		case <-timeout.C:
			t.Fatal("all initial polls did not start")
		}
	}
	cancel()
	select {
	case <-finished:
	case <-timeout.C:
		t.Fatal("server worker stayed blocked after cancellation")
	}
}
