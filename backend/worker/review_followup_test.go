package worker

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dell-infra-manager/backend/models"
	"github.com/dell-infra-manager/backend/notifier"
	"github.com/dell-infra-manager/backend/redfish"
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

func smtpPool(t *testing.T, failFirst bool) (*Pool, <-chan string) {
	t.Helper()
	pool, _ := newTestPool(t)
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
			subject := acceptTestMail(conn, failFirst)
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
	return pool, sent
}

func acceptTestMail(conn net.Conn, reject bool) string {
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
			for _, value := range []string{"OFFLINE", "CRITICAL", "barrier"} {
				if strings.Contains(string(body), value) {
					subject = value
					break
				}
			}
		case "QUIT":
			_ = peer.PrintfLine("221 bye")
			return subject
		default:
			return ""
		}
	}
}

func flushAlerts(t *testing.T, pool *Pool, sent <-chan string) string {
	t.Helper()
	pool.notif.SendAsync("job_failed", "test", "barrier", "barrier")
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
			switch health.Load() {
			case "offline":
				w.WriteHeader(http.StatusServiceUnavailable)
			case "Critical":
				_, _ = io.WriteString(w, `{"Status":{"Health":"Critical"}}`)
			default:
				_, _ = io.WriteString(w, `{"Status":{"Health":"OK"}}`)
			}
			return
		}
		_, _ = io.WriteString(w, `{"Members":[]}`)
	})
	return client, &health
}

func TestFirmwareUploadRecoveryReconcilesLostResponseAndShutdown(t *testing.T) {
	for _, scenario := range []string{"lost-response", "delayed-job", "shutdown"} {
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
							{"Id":"JID_uploaded","Name":"Firmware Update: BIOS","JobType":"FirmwareUpdate"}
						]}`)
						return
					}
					_, _ = io.WriteString(w, `{"Members":[{"Id":"JID_older","Name":"Firmware Update: BIOS","JobType":"FirmwareUpdate"}]}`)
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/MultipartUpload"):
					uploads.Add(1)
					if _, err := io.Copy(io.Discard, r.Body); err != nil {
						t.Error(err)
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
			case "lost-response":
				check("JID_uploaded", "")
			case "delayed-job":
				check("", uncertainFirmwareUpload)
			case "shutdown":
				check("", "")
				if lists.Load() != 1 {
					t.Fatalf("shutdown attempted queue reconciliation before recovery")
				}
				pool.recoverInterruptedFirmwareJobs()
				check("", "")
			}
			newVisible.Store(true)
			pool.recoverPendingFirmwareUpload(t.Context(), client, "test")
			check("JID_uploaded", "")
			if uploads.Load() != 1 || len(alerts.events) != 0 {
				t.Fatalf("expected one upload and no failure alert; got %d and %v", uploads.Load(), alerts.events)
			}
			var journals int
			if err := pool.db.Get(&journals, "SELECT COUNT(*) FROM firmware_uploads"); err != nil || journals != 0 {
				t.Fatalf("remaining upload journals %d (%v)", journals, err)
			}
		})
	}
}

func TestFirmwareUploadRecoverySkipsUnrelatedOrAmbiguousJobs(t *testing.T) {
	payload := models.FirmwareUpdatePayload{Component: "BIOS", CatalogPath: "firmware/BIOS.exe"}
	old := redfish.IDRACJob{ID: "JID_old", JobType: "FirmwareUpdate", Name: "Firmware Update: BIOS"}
	correct := redfish.IDRACJob{ID: "JID_correct", JobType: "FirmwareUpdate", Name: "Firmware Update: BIOS"}
	unrelated := redfish.IDRACJob{ID: "JID_other", JobType: "FirmwareUpdate", Name: "Firmware Update: Network Card"}
	previous := map[string]bool{old.ID: true}
	for _, queue := range [][]redfish.IDRACJob{{old, unrelated}, {old, correct, unrelated}, {old}} {
		if got := findUploadedFirmwareJob(payload, previous, queue); got != "" {
			t.Fatalf("incorrectly linked %s from %v", got, queue)
		}
	}
}
