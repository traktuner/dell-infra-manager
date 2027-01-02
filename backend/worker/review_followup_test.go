package worker

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dell-infra-manager/backend/api"
	"github.com/dell-infra-manager/backend/database"
	"github.com/dell-infra-manager/backend/models"
	"github.com/dell-infra-manager/backend/notifier"
	"github.com/dell-infra-manager/backend/redfish"
	"github.com/gin-gonic/gin"
)

func TestRealNotifierSendsAgainAfterOutageRecovery(t *testing.T) {
	pool, sent := smtpPool(t, false)
	client, health := alertRedfish(t)
	var state systemPollState
	poll := func(value string, count int) {
		health.Store(value)
		for range count {
			pool.pollSystem(t.Context(), client, "test", "fixture", &state)
		}
	}
	poll("offline", offlineAfterFailures)
	poll("OK", 1)
	poll("offline", offlineAfterFailures)
	if got := flushAlerts(t, pool, sent); got != "OFFLINE OFFLINE" {
		t.Fatalf("outage mail sequence %q", got)
	}
}

func TestRealNotifierRetriesCriticalSMTPFailureAndResetsOnOK(t *testing.T) {
	pool, sent := smtpPool(t, true)
	client, health := alertRedfish(t)
	var state systemPollState
	for _, value := range []string{"Critical", "Critical", "Critical", "OK", "Critical"} {
		health.Store(value)
		pool.pollSystem(t.Context(), client, "test", "fixture", &state)
	}
	if got := flushAlerts(t, pool, sent); got != "CRITICAL CRITICAL" {
		t.Fatalf("critical mail sequence after one failed send %q", got)
	}
}

func TestAcceptedMailWithoutQuitReplyIsNotRetried(t *testing.T) {
	pool, sent := smtpPoolWithQuit(t, false, false)
	client, health := alertRedfish(t)
	health.Store("Critical")
	var state systemPollState
	for range 2 {
		pool.pollSystem(t.Context(), client, "test", "fixture", &state)
	}
	if got := flushAlerts(t, pool, sent); got != "CRITICAL" {
		t.Fatalf("DATA accepted, deliveries %q", got)
	}
}

func smtpPool(t *testing.T, failFirst bool) (*Pool, <-chan string) {
	return smtpPoolWithQuit(t, failFirst, true)
}

func smtpPoolWithQuit(t *testing.T, failFirst, quitReply bool) (*Pool, <-chan string) {
	t.Helper()
	pool, _ := newTestPool(t)
	return pool, startTestSMTP(t, pool, failFirst, quitReply)
}

func startTestSMTP(t *testing.T, pool *Pool, failFirst, quitReply bool) <-chan string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	host, portText, _ := net.SplitHostPort(listener.Addr().String())
	port, _ := strconv.Atoi(portText)
	n := notifier.New(pool.db)
	if err := n.SaveSettings(&models.NotificationSettings{
		Enabled: true, SMTPHost: host, SMTPPort: port, SMTPFrom: "fixture@example.test",
		Recipients: `["recipient@example.test"]`, OnServerOffline: true, OnHealthCritical: true, OnJobFailed: true,
	}, ""); err != nil {
		t.Fatal(err)
	}
	pool.notif = n
	ctx, cancel := context.WithCancel(t.Context())
	notifierDone := make(chan struct{})
	go func() {
		defer close(notifierDone)
		n.Run(ctx)
	}()
	sent := make(chan string, 16)
	relayDone := make(chan struct{})
	go func() {
		defer close(relayDone)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			subject := acceptTestMail(conn, failFirst, quitReply)
			failFirst = false
			if subject != "" {
				select {
				case sent <- subject:
				case <-ctx.Done():
				}
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		_ = listener.Close()
		<-notifierDone
		<-relayDone
	})
	return sent
}

func acceptTestMail(conn net.Conn, reject, quitReply bool) string {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	peer := textproto.NewConn(conn)
	_ = peer.PrintfLine("220 localhost fixture")
	var subject string
	for {
		line, err := peer.ReadLine()
		if err != nil {
			return subject
		}
		cmd, _, _ := strings.Cut(line, " ")
		switch cmd {
		case "EHLO", "HELO", "MAIL", "RCPT":
			_ = peer.PrintfLine("250 OK")
		case "DATA":
			_ = peer.PrintfLine("354 send message")
			body, err := io.ReadAll(peer.DotReader())
			if err != nil {
				return ""
			}
			if reject {
				_ = peer.PrintfLine("451 temporary failure")
				return ""
			}
			_ = peer.PrintfLine("250 queued")
			for _, value := range []string{"OFFLINE", "CRITICAL", "barrier", "unknown"} {
				if strings.Contains(string(body), value) {
					subject = value
					break
				}
			}
		case "QUIT":
			if quitReply {
				_ = peer.PrintfLine("221 bye")
			}
			return subject
		default:
			return ""
		}
	}
}

func flushAlerts(t *testing.T, pool *Pool, sent <-chan string) string {
	t.Helper()
	pool.notif.ClearDedup(t.Context(), "job_failed", "barrier", "test")
	pool.notif.SendAsync("job_failed", "barrier", "barrier", "barrier")
	var alerts []string
	timeout := time.NewTimer(4 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case message := <-sent:
			if message == "barrier" {
				return strings.Join(alerts, " ")
			}
			alerts = append(alerts, message)
		case <-timeout.C:
			t.Fatal("SMTP did not pass the queue barrier")
		}
	}
}

func TestTrackedJobSurvivesFirstNotFound(t *testing.T) {
	pool, _ := newTestPool(t)
	workerExec(t, pool, `INSERT INTO jobs (id,server_id,type,status,idrac_job_id)
		VALUES ('job','test','firmware_update','running','JID_fixture')`)
	var answer atomic.Int32
	answer.Store(http.StatusNotFound)
	client := redfishFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if status := int(answer.Load()); status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		_, _ = io.WriteString(w, `{"Id":"JID_fixture","JobState":"Completed"}`)
	})
	var misses map[string]int
	check := func(want string) {
		t.Helper()
		misses = pool.checkJobs(t.Context(), client, "test", misses)
		var got string
		if err := pool.db.Get(&got, "SELECT status FROM jobs WHERE id='job'"); err != nil || got != want {
			t.Fatalf("status %q, want %q (%v)", got, want, err)
		}
	}
	check("running")
	check("running")
	answer.Store(http.StatusServiceUnavailable)
	check("running")
	answer.Store(http.StatusNotFound)
	check("running")
	check("running")
	answer.Store(http.StatusOK)
	check("done")
}

func TestTransientHardwareReadIsRetried(t *testing.T) {
	pool, _ := newTestPool(t)
	var memory, processors atomic.Int32
	client := redfishFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/Memory"):
			if memory.Add(1) == 1 {
				w.WriteHeader(503)
				return
			}
			_, _ = io.WriteString(w, `{"Members":[{"@odata.id":"/redfish/v1/Memory/slot1"}]}`)
		case strings.HasSuffix(r.URL.Path, "/Processors"):
			_, _ = io.WriteString(w, `{"Members":[{"@odata.id":"/redfish/v1/Processors/cpu1"}]}`)
		case strings.HasSuffix(r.URL.Path, "/slot1"):
			_, _ = io.WriteString(w, `{"MemoryDeviceType":"DDR4","Status":{"State":"Enabled"}}`)
		case strings.HasSuffix(r.URL.Path, "/cpu1"):
			if processors.Add(1) == 1 {
				w.WriteHeader(503)
				return
			}
			_, _ = io.WriteString(w, `{"TotalCores":8,"TotalThreads":16}`)
		default:
			_, _ = io.WriteString(w, `{"PowerState":"On"}`)
		}
	})
	var state systemPollState
	for range 3 {
		pool.pollSystem(t.Context(), client, "test", "fixture", &state)
	}
	var system string
	if err := pool.db.Get(&system, "SELECT system_json FROM server_cache"); err != nil ||
		!strings.Contains(system, `"MemoryType":"DDR4"`) || !strings.Contains(system, `"CoresPerCPU":8`) ||
		memory.Load() != 2 || processors.Load() != 2 {
		t.Fatalf("hardware reads memory=%d, CPU=%d, cached %s (%v)", memory.Load(), processors.Load(), system, err)
	}
}

func alertRedfish(t *testing.T) (*redfish.Client, *atomic.Value) {
	var health atomic.Value
	client := redfishFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/System.Embedded.1") {
			if health.Load() == "offline" {
				w.WriteHeader(http.StatusServiceUnavailable)
			} else {
				_, _ = fmt.Fprintf(w, `{"Status":{"Health":%q}}`, health.Load())
			}
			return
		}
		_, _ = io.WriteString(w, `{"Members":[]}`)
	})
	return client, &health
}

func TestFirmwareUploadTracksOnlyDirectConfirmation(t *testing.T) {
	for _, scenario := range []string{"confirmed", "lost-response", "delayed-job", "shutdown", "502"} {
		t.Run(scenario, func(t *testing.T) {
			pool, alerts := newTestPool(t)
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			const jobPayload = `{"component":"BIOS","catalog_path":"firmware/BIOS.exe"}`
			workerExec(t, pool, `INSERT INTO jobs (id,server_id,type,status,payload)
				VALUES ('upload','test','firmware_update','running',?)`, jobPayload)
			job := models.Job{ID: "upload", ServerID: "test", Payload: jobPayload}
			payload := models.FirmwareUpdatePayload{Component: "BIOS", CatalogPath: "firmware/BIOS.exe"}
			var uploads atomic.Int32
			var lists atomic.Int32
			var newVisible atomic.Bool
			client := redfishFixture(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/Jobs"):
					lists.Add(1)
					if newVisible.Load() {
						_, _ = io.WriteString(w, `{"Members":[
							{"Id":"JID_older","Name":"Firmware Update: BIOS","JobType":"FirmwareUpdate"},
							{"Id":"JID_other","Name":"Reboot","JobType":"Reboot"},
							{"Id":"JID_uploaded","Name":"Firmware Update: BIOS","JobType":"FirmwareUpdate","Version":"other","JobState":"Scheduled"}
						],"Members@odata.count":3}`)
						return
					}
					_, _ = io.WriteString(w, `{"Members":[{"Id":"JID_older","Name":"Firmware Update: BIOS","JobType":"FirmwareUpdate","JobState":"Completed"}],"Members@odata.count":1}`)
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/MultipartUpload"):
					uploads.Add(1)
					if _, err := io.Copy(io.Discard, r.Body); err != nil {
						t.Error(err)
					}
					if scenario == "confirmed" {
						w.Header().Set("Location", "/redfish/v1/TaskService/Tasks/JID_direct")
						w.WriteHeader(http.StatusAccepted)
						return
					}
					if scenario == "502" {
						w.WriteHeader(http.StatusBadGateway)
						return
					}
					if scenario == "lost-response" {
						newVisible.Store(true)
					}
					if scenario == "shutdown" {
						stop()
					}
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					_ = conn.Close()
				default:
					t.Errorf("unexpected Redfish request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			})
			pool.stageFirmware(ctx, client, job, payload, "BIOS.exe", strings.NewReader("package"), 7)

			check := func(location, result string) {
				t.Helper()
				var status, gotLocation, gotResult string
				err := pool.db.QueryRow(`SELECT status, COALESCE(idrac_job_id,''), COALESCE(result,'') FROM jobs WHERE id='upload'`).
					Scan(&status, &gotLocation, &gotResult)
				if err != nil || status != "running" || location != gotLocation || result != gotResult {
					t.Fatalf("running upload location %q, result %q; got %s, %q, %q (%v)",
						location, result, status, gotLocation, gotResult, err)
				}
			}
			switch scenario {
			case "confirmed":
				check("/redfish/v1/TaskService/Tasks/JID_direct", "")
				var journals int
				if err := pool.db.Get(&journals, "SELECT COUNT(*) FROM firmware_uploads"); err != nil || journals != 0 || len(alerts.events) != 0 || uploads.Load() != 1 {
					t.Fatalf("journals=%d alerts=%v uploads=%d err=%v", journals, alerts.events, uploads.Load(), err)
				}
				return
			case "lost-response", "delayed-job", "502":
				check("", uncertainFirmwareUpload)
			case "shutdown":
				check("", "")
				if lists.Load() != 1 {
					t.Fatalf("shutdown attempted queue reconciliation before recovery")
				}
				pool.recoverInterruptedFirmwareJobs()
				check("", uncertainFirmwareUpload)
			}
			newVisible.Store(true)
			pool.recoverPendingFirmwareUpload(t.Context(), "test")
			check("", uncertainFirmwareUpload)
			if lists.Load() != 1 || uploads.Load() != 1 || len(alerts.events) != 1 {
				t.Fatalf("lists=%d uploads=%d alerts=%v", lists.Load(), uploads.Load(), alerts.events)
			}
			var journals int
			if err := pool.db.Get(&journals, "SELECT COUNT(*) FROM firmware_uploads"); err != nil || journals != 1 {
				t.Fatalf("remaining upload journals %d (%v)", journals, err)
			}
		})
	}
}

func TestOfflineRetriesAfterSMTPFailure(t *testing.T) {
	pool, sent := smtpPool(t, true)
	client, health := alertRedfish(t)
	var state systemPollState
	health.Store("offline")
	for range offlineAfterFailures + 2 {
		pool.pollSystem(t.Context(), client, "test", "fixture", &state)
	}
	if got := flushAlerts(t, pool, sent); got != "OFFLINE" {
		t.Fatalf("mail after temporary failure = %q", got)
	}
}

func TestDeliveredAlertsStaySilentUntilRecovery(t *testing.T) {
	pool, sent := smtpPool(t, false)
	client, health := alertRedfish(t)
	var state systemPollState
	poll := func(value string, count int) {
		health.Store(value)
		for range count {
			pool.pollSystem(t.Context(), client, "test", "fixture", &state)
		}
	}
	poll("Critical", 1)
	poll("offline", offlineAfterFailures)
	if got := flushAlerts(t, pool, sent); got != "CRITICAL OFFLINE" {
		t.Fatalf("initial alerts %q", got)
	}
	workerExec(t, pool, "UPDATE notification_dedup SET sent_at=datetime('now','-2 hours') WHERE event!='job_failed'")
	state = systemPollState{}
	poll("offline", offlineAfterFailures+1)
	poll("Critical", 1)
	poll("OK", 1)
	poll("Critical", 1)
	poll("offline", offlineAfterFailures)
	if got := flushAlerts(t, pool, sent); got != "CRITICAL OFFLINE" {
		t.Fatalf("expected only new transitions after recovery, got %q", got)
	}
}

func TestIncompleteSnapshotNeverUploads(t *testing.T) {
	pool, _ := newTestPool(t)
	workerExec(t, pool, "INSERT INTO jobs (id,server_id,type,status) VALUES ('upload','test','firmware_update','running')")
	var uploads atomic.Int32
	client := redfishFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			uploads.Add(1)
			w.WriteHeader(202)
			return
		}
		_, _ = io.WriteString(w, `{"Members":[],"Members@odata.count":1}`)
	})
	pool.stageFirmware(t.Context(), client, models.Job{ID: "upload", ServerID: "test"}, models.FirmwareUpdatePayload{}, "pkg.exe", strings.NewReader("pkg"), 3)
	var status string
	var journals int
	err := pool.db.QueryRow("SELECT status, (SELECT count(*) FROM firmware_uploads) FROM jobs").Scan(&status, &journals)
	if err != nil || status != "failed" || journals != 0 || uploads.Load() != 0 {
		t.Fatalf("status=%s journals=%d uploads=%d err=%v", status, journals, uploads.Load(), err)
	}
}

func TestRestartedUploadAlertsOnceAndNeverAdoptsLateJob(t *testing.T) {
	pool, alerts := newTestPool(t)
	workerExec(t, pool, `INSERT INTO jobs (id,server_id,type,status,payload)
		VALUES ('upload','test','firmware_update','running','{"component":"BIOS"}')`)
	workerExec(t, pool, `INSERT INTO firmware_uploads (job_id,previous_job_ids) VALUES ('upload','{}')`)
	for range 2 {
		pool.recoverInterruptedFirmwareJobs()
		pool.recoverPendingFirmwareUpload(t.Context(), "test")
	}
	if len(alerts.events) != 1 {
		t.Errorf("uncertainty alerts %v", alerts.events)
	}
	// Trigger a real queue read during polling: another tracked job went
	// missing. A late matching BIOS entry is now visible in that snapshot.
	workerExec(t, pool, `INSERT INTO jobs(id,server_id,type,status,idrac_job_id)
		VALUES ('other','test','bios_config','running','JID_missing')`)
	var delivered atomic.Int32
	client := redfishFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/Jobs") {
			delivered.Add(1)
			fmt.Fprint(w, `{"Members":[{"Id":"JID_late","JobType":"FirmwareUpdate","Name":"Firmware Update: BIOS","JobState":"Completed"},{"Id":"JID_missing","JobState":"New"}],"Members@odata.count":2}`)
			return
		}
		http.NotFound(w, r)
	})
	pool.checkJobs(t.Context(), client, "test", map[string]int{"other": 2})
	pool.recoverPendingFirmwareUpload(t.Context(), "test")
	if delivered.Load() != 1 {
		t.Fatal("late firmware job was not delivered")
	}
	var unchanged int
	if err := pool.db.Get(&unchanged, "SELECT count(*) FROM jobs WHERE idrac_job_id IS NULL AND result=? AND status='running'", uncertainFirmwareUpload); err != nil || unchanged != 1 || len(alerts.events) != 1 {
		t.Fatalf("late match or repeated alert: unchanged=%d alerts=%v err=%v", unchanged, alerts.events, err)
	}
}

func TestUnmatchedUploadBlocksUntilLocalDismissal(t *testing.T) {
	pool, sent := smtpPool(t, false)
	workerExec(t, pool, `INSERT INTO jobs (id,server_id,type,status,payload) VALUES
		('first','test','firmware_update','running','{"component":"BIOS"}'),
		('next','test','firmware_update','queued','invalid')`)
	workerExec(t, pool, "INSERT INTO firmware_uploads(job_id,previous_job_ids) VALUES ('first','{}')")
	for range 2 {
		pool.recoverPendingFirmwareUpload(t.Context(), "test")
		pool.processNextFirmwareJob(t.Context())
	}
	if got := flushAlerts(t, pool, sent); got != "unknown" {
		t.Fatalf("uncertainty mail sequence %q", got)
	}
	var status string
	if err := pool.db.Get(&status, "SELECT status FROM jobs WHERE id='next'"); err != nil || status != "queued" {
		t.Fatalf("second upload bypassed hold: %s (%v)", status, err)
	}
	router := gin.New()
	router.POST("/servers/:id/jobs/:jid/dismiss", api.NewJobsHandler(pool.db, pool.hub).DismissFirmwareUpload)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest("POST", "/servers/test/jobs/first/dismiss", strings.NewReader(`{"confirm_local_only":true}`)))
	if rec.Code != 204 {
		t.Fatalf("dismissal failed: %d %s", rec.Code, rec.Body)
	}
	// An invalid payload proves the worker claims the next row without a download.
	pool.processNextFirmwareJob(t.Context())
	var result string
	if err := pool.db.Get(&result, "SELECT result FROM jobs WHERE id='next' AND status='failed'"); err != nil || !strings.Contains(result, "invalid payload") {
		t.Fatalf("next job not processed: %s (%v)", result, err)
	}
}

func TestCriticalAlertResetsOnWarningButNotMissingHealth(t *testing.T) {
	pool, sent := smtpPool(t, false)
	client, health := alertRedfish(t)
	var state systemPollState
	for _, value := range []string{"Critical", "", "Critical", "Warning", "Critical"} {
		health.Store(value)
		pool.pollSystem(t.Context(), client, "test", "fixture", &state)
	}
	if got := flushAlerts(t, pool, sent); got != "CRITICAL CRITICAL" {
		t.Fatalf("critical transitions %q", got)
	}
}

func TestRecoverySurvivesRestartBeforeNotifierDrains(t *testing.T) {
	pool, _ := newTestPool(t)
	client, health := alertRedfish(t)
	workerExec(t, pool, "UPDATE server_cache SET status='offline',last_seen=CURRENT_TIMESTAMP,system_json='{\"Status\":{\"Health\":\"Critical\"}}'")
	workerExec(t, pool, `INSERT INTO notification_dedup VALUES ('test','server_offline',CURRENT_TIMESTAMP),('test','health_critical',CURRENT_TIMESTAMP)`)
	// Drop everything still in the old process's notification channel.
	pool.notif = notifier.New(pool.db)
	health.Store("OK")
	pool.pollSystem(t.Context(), client, "test", "fixture", &systemPollState{})
	if got, _ := pool.previousStatus("test"); got != "online" {
		t.Fatal("recovery was not saved")
	}
	if err := pool.db.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := database.Open(pool.cfg.Database.Path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	pool.db = restarted
	sent := startTestSMTP(t, pool, false, true)
	var state systemPollState
	health.Store("offline")
	for range offlineAfterFailures {
		pool.pollSystem(t.Context(), client, "test", "fixture", &state)
	}
	health.Store("Critical")
	pool.pollSystem(t.Context(), client, "test", "fixture", &state)
	if got := flushAlerts(t, pool, sent); got != "OFFLINE CRITICAL" {
		t.Fatalf("new incidents after restart delivered %q", got)
	}
}

func TestUploadPreflightBlocksPendingOrUnresolvedFirmware(t *testing.T) {
	for _, tc := range []struct {
		name, queue, local string
	}{
		{"scheduled after dismissal", `{"Members":[{"Id":"late","Name":"Firmware Update: BIOS","JobType":"FirmwareUpdate","JobState":"Scheduled"}],"Members@odata.count":1}`, ""},
		{"package", `{"Members":[{"Id":"late","Name":"BIOS.EXE","JobState":"Running"}],"Members@odata.count":1}`, ""},
		{"unknown component", `{"Members":[{"Id":"late","JobType":"FirmwareUpdate","JobState":"New"}],"Members@odata.count":1}`, ""},
		{"unknown state", `{"Members":[{"Id":"late","Name":"Firmware Update: BIOS"}],"Members@odata.count":1}`, ""},
		{"tracked different version", `{"Members":[],"Members@odata.count":0}`, `{"component":"bios","catalog_path":"other.exe","version":"2"}`},
		{"tracked package", `{"Members":[],"Members@odata.count":0}`, `{"component":"System BIOS","catalog_path":"firmware/BIOS.exe"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, _ := newTestPool(t)
			workerExec(t, pool, "INSERT INTO jobs (id,server_id,type,status) VALUES ('upload','test','firmware_update','running')")
			if tc.local != "" {
				workerExec(t, pool, "INSERT INTO jobs (id,server_id,type,status,payload,idrac_job_id) VALUES ('other','test','firmware_update','running',?,'remote')", tc.local)
			}
			var uploads atomic.Int32
			client := redfishFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					uploads.Add(1)
					w.Header().Set("Location", "/redfish/v1/TaskService/Tasks/JID_duplicate")
					w.WriteHeader(202)
					return
				}
				fmt.Fprint(w, tc.queue)
			})
			pool.stageFirmware(t.Context(), client, models.Job{ID: "upload", ServerID: "test"}, models.FirmwareUpdatePayload{Component: "BIOS", CatalogPath: "firmware/BIOS.exe"}, "BIOS.exe", strings.NewReader("pkg"), 3)
			var result string
			if err := pool.db.Get(&result, "SELECT result FROM jobs WHERE id='upload' AND status='failed'"); err != nil || !strings.Contains(result, "not uploaded") || uploads.Load() != 0 {
				t.Fatalf("uploads=%d result=%q err=%v", uploads.Load(), result, err)
			}
		})
	}
}

func TestTrackedFirmwareStillPendingAfterRepeated404WithPartialQueue(t *testing.T) {
	pool, _ := newTestPool(t)
	workerExec(t, pool, `INSERT INTO jobs (id,server_id,type,status,idrac_job_id)
		VALUES ('job','test','firmware_update','running','JID_pending')`)
	client := redfishFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/Jobs") {
			w.WriteHeader(206)
			fmt.Fprint(w, `{"Members":[],"Members@odata.count":0}`)
			return
		}
		http.NotFound(w, r)
	})
	var misses map[string]int
	for range 4 {
		misses = pool.checkJobs(t.Context(), client, "test", misses)
	}
	var status string
	if err := pool.db.Get(&status, "SELECT status FROM jobs WHERE id='job'"); err != nil || status != "running" {
		t.Fatalf("partial queue released an unresolved upload: %q, %v", status, err)
	}
}

func TestGatewayErrorThenDismissalDoesNotRepeatScheduledUpload(t *testing.T) {
	pool, _ := newTestPool(t)
	var uploads atomic.Int32
	var visible atomic.Bool
	client := redfishFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			_, _ = io.Copy(io.Discard, r.Body)
			uploads.Add(1)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if visible.Load() {
			fmt.Fprint(w, `{"Members":[{"Id":"late","Name":"Firmware Update: BIOS","JobState":"Scheduled"}],"Members@odata.count":1}`)
			return
		}
		fmt.Fprint(w, `{"Members":[],"Members@odata.count":0}`)
	})
	stage := func(id, confirmation string) {
		workerExec(t, pool, `INSERT INTO jobs(id,server_id,type,status,payload) VALUES (?,'test','firmware_update','running','{"component":"BIOS","catalog_path":"BIOS.exe"}')`, id)
		pool.stageFirmware(t.Context(), client, models.Job{ID: id, ServerID: "test"}, models.FirmwareUpdatePayload{Component: "BIOS", CatalogPath: "BIOS.exe", ConfirmRetryOf: confirmation}, "BIOS.exe", strings.NewReader("pkg"), 3)
	}
	dismiss := func(id string) {
		t.Helper()
		router := gin.New()
		router.POST("/servers/:id/jobs/:jid/dismiss", api.NewJobsHandler(pool.db, pool.hub).DismissFirmwareUpload)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest("POST", "/servers/test/jobs/"+id+"/dismiss", strings.NewReader(`{"confirm_local_only":true}`)))
		if rec.Code != 204 {
			t.Fatalf("dismissal failed: %d %s", rec.Code, rec.Body)
		}
	}
	stage("first", "")
	dismiss("first")
	workerExec(t, pool, "DELETE FROM jobs WHERE id='first'")
	if err := pool.db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := database.Open(pool.cfg.Database.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pool.db = db
	stage("invisible", "")
	if uploads.Load() != 1 {
		t.Fatalf("duplicate upload while queue is still empty: %d", uploads.Load())
	}
	visible.Store(true)
	stage("retry", "first")
	var result string
	if err := pool.db.Get(&result, `SELECT result FROM jobs WHERE id='retry' AND status='failed'`); err != nil || !strings.Contains(result, "late") || uploads.Load() != 1 {
		t.Fatalf("uploads=%d result=%q err=%v", uploads.Load(), result, err)
	}
	visible.Store(false)
	stage("confirmed", "first")
	if uploads.Load() != 2 {
		t.Fatal("explicit confirmation did not permit a fresh upload")
	}
	var latest string
	if err := pool.db.Get(&latest, "SELECT job_id FROM firmware_retries"); err != nil || latest != "confirmed" {
		t.Fatalf("confirmation not consumed before POST: %q, %v", latest, err)
	}
	dismiss("confirmed")
	stage("stale", "first")
	if uploads.Load() != 2 {
		t.Fatal("stale confirmation allowed a third upload")
	}
}

func TestRecoveryAndAlertResetCommitTogether(t *testing.T) {
	pool, _ := newTestPool(t)
	workerExec(t, pool, "UPDATE server_cache SET status='offline'")
	workerExec(t, pool, `CREATE TRIGGER reject_reset BEFORE INSERT ON notification_resets
		WHEN NEW.event='health_critical' BEGIN SELECT RAISE(ABORT,'test failure'); END`)
	client, health := alertRedfish(t)
	health.Store("OK")
	pool.pollSystem(t.Context(), client, "test", "fixture", &systemPollState{})
	var count int
	status, err := pool.previousStatus("test")
	if err != nil || status != "offline" || pool.db.Get(&count, "SELECT count(*) FROM notification_resets") != nil || count != 0 {
		t.Fatalf("partial recovery: status=%q pending=%d err=%v", status, count, err)
	}
}

func TestCriticalAlertSurvivesPersistentResetFailure(t *testing.T) {
	pool, sent := smtpPool(t, false)
	workerExec(t, pool, `CREATE TRIGGER fail_reset BEFORE DELETE ON notification_resets
		WHEN OLD.event='health_critical' BEGIN SELECT RAISE(ABORT,'persistent failure'); END`)
	client, health := alertRedfish(t)
	var state systemPollState
	for _, value := range []string{"Critical", "OK", "Critical", "Critical", "Critical"} {
		health.Store(value)
		pool.pollSystem(t.Context(), client, "test", "fixture", &state)
	}
	if got := flushAlerts(t, pool, sent); got != "CRITICAL CRITICAL" {
		t.Fatalf("expected mail for both incidents despite failed reset, got %q", got)
	}
}

func TestTransientResetFailureDoesNotSuppressNextIncident(t *testing.T) {
	pool, sent := smtpPool(t, false)
	client, health := alertRedfish(t)
	var state systemPollState
	poll := func(value string) {
		health.Store(value)
		pool.pollSystem(t.Context(), client, "test", "fixture", &state)
	}
	poll("Critical")
	if got := flushAlerts(t, pool, sent); got != "CRITICAL" {
		t.Fatal(got)
	}
	workerExec(t, pool, `CREATE TRIGGER fail_reset BEFORE DELETE ON notification_resets
		WHEN OLD.event='health_critical' BEGIN SELECT RAISE(ABORT,'temporary failure'); END`)
	poll("OK")
	if got := flushAlerts(t, pool, sent); got != "" {
		t.Fatal(got)
	}
	workerExec(t, pool, "DROP TRIGGER fail_reset")
	poll("Critical")
	poll("Critical")
	if got := flushAlerts(t, pool, sent); got != "CRITICAL" {
		t.Fatalf("new incident after failed reset delivered %q", got)
	}
	var pending int
	if err := pool.db.Get(&pending, "SELECT count(*) FROM notification_resets"); err != nil || pending != 0 {
		t.Fatalf("pending resets=%d err=%v", pending, err)
	}
}

func TestUploadRequiresFreshDirectJobAndMatchingCompletion(t *testing.T) {
	for _, tc := range []struct{ name, location, returned, want string }{
		{"stale", "/redfish/v1/TaskService/Tasks/JID_old", "JID_old", "unknown"},
		{"stale case", "/redfish/v1/Managers/iDRAC.Embedded.1/Jobs/jid_old", "jid_old", "unknown"},
		{"unrelated", "/redfish/v1/Systems/JID_new", "JID_new", "unknown"},
		{"bare", "JID_new", "JID_new", "unknown"},
		{"nested", "/redfish/v1/TaskService/Tasks/a/JID_new", "JID_new", "unknown"},
		{"foreign", "https://other.invalid/redfish/v1/TaskService/Tasks/JID_new", "JID_new", "unknown"},
		{"mismatch", "/redfish/v1/TaskService/Tasks/JID_new", "JID_old", "running"},
		{"missing id", "/redfish/v1/TaskService/Tasks/JID_new", "", "running"},
		{"job", "/redfish/v1/Managers/iDRAC.Embedded.1/Jobs/JID_new", "JID_new", "done"},
		{"task", "/redfish/v1/TaskService/Tasks/JID_new", "JID_new", "done"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, _ := newTestPool(t)
			workerExec(t, pool, "INSERT INTO jobs(id,server_id,type,status) VALUES ('upload','test','firmware_update','running')")
			client := redfishFixture(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost:
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set("Location", tc.location)
					w.WriteHeader(202)
				case strings.HasSuffix(r.URL.Path, "/Jobs"):
					fmt.Fprint(w, `{"Members":[{"Id":"JID_old","JobState":"Completed"}],"Members@odata.count":1}`)
				default:
					fmt.Fprintf(w, `{"Id":%q,"JobState":"Completed"}`, tc.returned)
				}
			})
			pool.stageFirmware(t.Context(), client, models.Job{ID: "upload", ServerID: "test"}, models.FirmwareUpdatePayload{CatalogPath: "bios.exe"}, "bios.exe", strings.NewReader("pkg"), 3)
			pool.checkJobs(t.Context(), client, "test", nil)
			var got string
			if err := pool.db.Get(&got, `SELECT CASE WHEN status='running' AND idrac_job_id IS NULL AND result=? THEN 'unknown' ELSE status END FROM jobs WHERE id='upload'`, uncertainFirmwareUpload); err != nil || got != tc.want {
				t.Fatalf("got %q want %q err=%v", got, tc.want, err)
			}
		})
	}
}
