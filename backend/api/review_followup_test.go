package api

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/ssh"
)

func TestDeleteGoneAndUnreachableJobs(t *testing.T) {
	var remoteStatus atomic.Int32
	remoteStatus.Store(http.StatusNotFound)
	idrac := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(remoteStatus.Load()))
	}))
	defer idrac.Close()
	db, router := testRouter(t, false, idrac.URL)
	const endpoint = "/api/v1/servers/test/jobs/job"
	seed := func(state string) {
		t.Helper()
		mustExec(t, db, `INSERT INTO jobs (id,server_id,type,status,idrac_job_id)
			VALUES ('job','test','firmware_update',?,'JID_fixture')`, state)
	}
	for _, tc := range []struct {
		name, state string
		want        int
		remaining   int
	}{
		{"unconfirmed-active", "running", 502, 1},
		{"gone-terminal", "done", 204, 0},
		{"remote-rejection", "done", 502, 1},
		{"offline-done", "done", 204, 0},
		{"offline-failed", "failed", 204, 0},
		{"offline-active", "running", 502, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			switch tc.name {
			case "remote-rejection":
				remoteStatus.Store(http.StatusForbidden)
			case "offline-done":
				idrac.Close()
			}
			mustExec(t, db, "DELETE FROM jobs")
			seed(tc.state)
			if got := request(t, router, http.MethodDelete, endpoint, nil).Code; got != tc.want {
				t.Errorf("status %d, want %d", got, tc.want)
			}
			var count int
			if err := db.Get(&count, "SELECT COUNT(*) FROM jobs"); err != nil || count != tc.remaining {
				t.Fatalf("local rows %d, want %d (%v)", count, tc.remaining, err)
			}
		})
	}
}

func TestIDRACMutationsFinishAfterBrowserDisconnect(t *testing.T) {
	for _, tc := range []struct {
		name, method, endpoint, body string
		wantStatus, wantJobs         int
	}{
		{"bios", "PATCH", "/bios/settings", `{"attributes":{"fixture":1}}`, 202, 1},
		{"delete", "DELETE", "/jobs/job", "", 204, 0},
		{"clear", "DELETE", "/jobs", "", 200, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			idrac := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				cancel() // iDRAC has received the write; the browser now disconnects.
				if r.Method == http.MethodPatch {
					w.Header().Set("Location", "/redfish/v1/TaskService/Tasks/JID_fixture")
					w.WriteHeader(http.StatusAccepted)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer idrac.Close()
			db, router := testRouter(t, false, idrac.URL)
			if tc.name != "bios" {
				mustExec(t, db, `INSERT INTO jobs (id,server_id,type,status,idrac_job_id)
					VALUES ('job','test','firmware_update','running','JID_fixture')`)
			}
			req := httptest.NewRequestWithContext(ctx, tc.method, "/api/v1/servers/test"+tc.endpoint, strings.NewReader(tc.body))
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if ctx.Err() == nil || rec.Code != tc.wantStatus {
				t.Errorf("status %d, want %d after disconnect: %s", rec.Code, tc.wantStatus, rec.Body)
			}
			var count int
			if err := db.Get(&count, "SELECT COUNT(*) FROM jobs"); err != nil || count != tc.wantJobs {
				t.Fatalf("local rows %d, want %d (%v)", count, tc.wantJobs, err)
			}
		})
	}
}

func TestConsoleHostKeyAPIRequiresAuthAndRejectsCrossOrigin(t *testing.T) {
	_, router := testRouter(t, true, "127.0.0.1:1")
	for _, tc := range []struct {
		headers http.Header
		want    int
	}{
		{nil, 401},
		{http.Header{"X-Test-User": {"fixture"}, "Sec-Fetch-Site": {"cross-site"}}, 403},
		{http.Header{"X-Test-User": {"fixture"}}, 400},
	} {
		t.Run(fmt.Sprint(tc.want), func(t *testing.T) {
			const endpoint = "/api/v1/servers/test/console/host-key"
			if got := request(t, router, http.MethodDelete, endpoint, tc.headers).Code; got != tc.want {
				t.Fatalf("status %d, want %d", got, tc.want)
			}
		})
	}
}

func TestConsoleOnlyAuthenticatesWithPinnedOrVerifiedReplacement(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	old := newSSHSigner(t)
	otherTypeKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	replacement, err := ssh.NewSignerFromKey(otherTypeKey)
	if err != nil {
		t.Fatal(err)
	}
	db, _ := testRouter(t, false, listener.Addr().String())
	handler := NewConsoleHandler(db)
	_, handler.sshPort, _ = net.SplitHostPort(listener.Addr().String())
	if err := handler.hostKeyCallback(t.Context(), "test")(listener.Addr().String(), nil, old.PublicKey()); err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.GET("/console/:id", handler.Connect)
	router.GET("/console/:id/host-key", handler.InspectHostKey)
	router.DELETE("/console/:id/host-key", handler.ForgetHostKey)
	server := httptest.NewServer(router)
	defer server.Close()

	var passwordAttempts atomic.Int32
	passwordCheck := func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) {
		passwordAttempts.Add(1)
		return nil, errors.New("fixture rejects login")
	}
	withBoth := &ssh.ServerConfig{PasswordCallback: passwordCheck}
	withBoth.AddHostKey(old)
	withBoth.AddHostKey(replacement)
	withReplacement := &ssh.ServerConfig{PasswordCallback: passwordCheck}
	withReplacement.AddHostKey(replacement)
	var sshOptions atomic.Pointer[ssh.ServerConfig]
	sshOptions.Store(withBoth)
	listenDone := make(chan struct{})
	go func() {
		defer close(listenDone)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			server, _, _, err := ssh.NewServerConn(conn, sshOptions.Load())
			if err == nil {
				_ = server.Close()
			}
			_ = conn.Close()
		}
	}()
	defer func() {
		_ = listener.Close()
		<-listenDone
	}()
	tryConsole := func(wantPasswords int32) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/console/test", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer ws.CloseNow()
		if _, frame, err := ws.Read(ctx); err != nil || !strings.Contains(string(frame), "SSH connection failed") {
			t.Fatalf("unexpected console frame %q (%v)", frame, err)
		}
		if got := passwordAttempts.Load(); got != wantPasswords {
			t.Fatalf("password attempts %d, want %d", got, wantPasswords)
		}
	}

	tryConsole(1) // ECDSA is preferred by default, but the saved Ed25519 pin wins.
	sshOptions.Store(withReplacement)
	tryConsole(1) // A changed algorithm must not silently replace the pin.

	const endpoint = "/console/test/host-key"
	rec := request(t, router, http.MethodGet, endpoint, nil)
	var change hostKeyChange
	if err := json.Unmarshal(rec.Body.Bytes(), &change); err != nil || rec.Code != 200 ||
		change.OldFingerprint != ssh.FingerprintSHA256(old.PublicKey()) ||
		change.NewFingerprint != ssh.FingerprintSHA256(replacement.PublicKey()) || passwordAttempts.Load() != 1 {
		t.Fatalf("host key inspection returned %d %v (%v)", rec.Code, change, err)
	}
	forget := func(change hostKeyChange, want int) {
		t.Helper()
		payload, err := json.Marshal(change)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodDelete, endpoint, bytes.NewReader(payload))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("forget returned %d, want %d: %s", rec.Code, want, rec.Body)
		}
	}
	forget(hostKeyChange{OldFingerprint: change.OldFingerprint, NewFingerprint: "SHA256:stale"}, 409)
	tryConsole(1)
	forget(change, 204)
	if passwordAttempts.Load() != 1 {
		t.Fatal("verifying the replacement sent a password")
	}
	tryConsole(2)
	pin, err := handler.loadHostKey(t.Context(), "test", listener.Addr().String())
	if err != nil || pin.KeyType != replacement.PublicKey().Type() || pin.Fingerprint != change.NewFingerprint {
		t.Fatalf("replacement pin %v, %v", pin, err)
	}
}

func TestActiveDeleteRequiresSingleSnapshotAfter404(t *testing.T) {
	for _, tc := range []struct {
		state, page string
		want        int
	}{
		{"running", `{"Members":[{"Id":"JID_fixture"}]}`, 502},
		{"queued", `{"Members":[{"Id":"JID_fixture"}]}`, 502},
		{"queued", `{"Members":[]}`, 502},
		{"running", `{"Members":[{"Id":"JID_2"}]}`, 502},
		{"running", "", 204},
	} {
		t.Run(tc.state+tc.page, func(t *testing.T) {
			var reads atomic.Int32
			idrac := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					w.WriteHeader(404)
					return
				}
				reads.Add(1)
				if tc.page == "" {
					fmt.Fprint(w, `{"Members":[{"Id":"JID_1"}],"Members@odata.count":1}`)
					return
				}
				if r.URL.Query().Get("$skip") == "1" {
					fmt.Fprint(w, tc.page)
					return
				}
				fmt.Fprint(w, `{"Members":[{"Id":"JID_1"}],"Members@odata.count":2,"Members@odata.nextLink":"/redfish/v1/Managers/iDRAC.Embedded.1/Jobs?$skip=1"}`)
			}))
			defer idrac.Close()
			db, router := testRouter(t, false, idrac.URL)
			mustExec(t, db, `INSERT INTO jobs (id,server_id,type,status,idrac_job_id)
				VALUES ('job','test','firmware_update',?,'/redfish/v1/TaskService/Tasks/JID_fixture')`, tc.state)
			got := request(t, router, "DELETE", "/api/v1/servers/test/jobs/job", nil)
			var rows int
			if err := db.Get(&rows, "SELECT COUNT(*) FROM jobs"); err != nil || got.Code != tc.want || (rows == 0) != (tc.want == 204) || reads.Load() != 1 {
				t.Fatalf("status=%d rows=%d queue reads=%d err=%v", got.Code, rows, reads.Load(), err)
			}
		})
	}
}

func TestDismissOnlyConfirmedUncertainUploadLocally(t *testing.T) {
	var calls atomic.Int32
	idrac := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(500) }))
	defer idrac.Close()
	db, router := testRouter(t, false, idrac.URL)
	mustExec(t, db, `INSERT INTO jobs (id,server_id,type,status,result) VALUES
		('job','test','firmware_update','running','Unknown outcome'),
		('active','test','firmware_update','running',NULL),
		('queued','test','firmware_update','queued',NULL),
		('bios','test','bios_config','running','Unknown outcome'),
		('missing','test','firmware_update','running','Unknown outcome'),
		('linked','test','firmware_update','running','Unknown outcome')`)
	mustExec(t, db, "UPDATE jobs SET idrac_job_id='JID_tracked' WHERE id='linked'")
	mustExec(t, db, "INSERT INTO firmware_uploads(job_id,previous_job_ids) SELECT id,'{}' FROM jobs WHERE id!='missing'")
	const base = "/api/v1/servers/test/jobs/"
	const confirmed = `{"confirm_local_only":true}`
	dismiss := func(id, body string, want int) {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest("POST", base+id+"/dismiss", strings.NewReader(body)))
		if rec.Code != want {
			t.Errorf("dismiss %s=%d, want %d: %s", id, rec.Code, want, rec.Body)
		}
	}
	if got := request(t, router, "DELETE", base+"job", nil); got.Code != 409 {
		t.Fatalf("ordinary delete=%d", got.Code)
	}
	for _, body := range []string{"", "{}", `{"confirm_local_only":false}`} {
		dismiss("job", body, 400)
	}
	for _, id := range []string{"active", "queued", "linked", "bios", "missing"} {
		dismiss(id, confirmed, 409)
	}
	for _, endpoint := range []string{"/api/v1/jobs", "/api/v1/servers/test/jobs"} {
		resp := request(t, router, "GET", endpoint, nil)
		var jobs []struct {
			ID      string
			Unknown bool `json:"outcome_unknown"`
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &jobs); err != nil || len(jobs) != 6 {
			t.Fatal("missing jobs", err)
		}
		for _, j := range jobs {
			if j.Unknown != (j.ID == "job") {
				t.Errorf("%s unexpected dismissal flag for %s", endpoint, j.ID)
			}
		}
	}
	dismiss("job", confirmed, 204)
	dismiss("job", confirmed, 409)
	var status, result string
	var journals int
	err := db.QueryRow("SELECT status, result, (SELECT count(*) FROM firmware_uploads WHERE job_id=jobs.id) FROM jobs WHERE id='job' AND finished_at IS NOT NULL").Scan(&status, &result, &journals)
	if err != nil || status != "failed" || !strings.Contains(result, "iDRAC queue was not changed") || journals != 0 || calls.Load() != 0 {
		t.Fatalf("status=%s result=%s journals=%d remote=%d err=%v", status, result, journals, calls.Load(), err)
	}
}

func TestDisabledHostKeyRecoveryExplainsManualPath(t *testing.T) {
	_, router := testRouter(t, false, "")
	for _, method := range []string{"GET", "DELETE"} {
		rec := request(t, router, method, "/api/v1/servers/test/console/host-key", nil)
		if rec.Code != 403 || !strings.Contains(rec.Body.String(), "proxy authentication") || !strings.Contains(rec.Body.String(), "README") {
			t.Errorf("%s: %d %s", method, rec.Code, rec.Body)
		}
	}
}

func TestPortBounds(t *testing.T) {
	_, router := testRouter(t, false, "https://127.0.0.1:443")
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"PUT", "/servers/test", `{"port":%d}`, 200},
		{"POST", "/servers", `{"name":"fixture","hostname":"fixture%[1]d.invalid","username":"fixture","password":"fixture","port":%[1]d}`, 201},
		{"PUT", "/settings/notifications", `{"smtp_port":%d}`, 200},
	} {
		for _, port := range []int{-1, 0, 1, 65535, 65536} {
			want := tc.want
			if port < 1 || port > 65535 {
				want = 400
			}
			req := httptest.NewRequest(tc.method, "/api/v1"+tc.path, strings.NewReader(fmt.Sprintf(tc.body, port)))
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != want {
				t.Errorf("%s port %d: status %d, want %d", tc.path, port, rec.Code, want)
			}
		}
	}
}

func TestDeleteLiveJobRequiresExplicitConfirmationAndCurrentState(t *testing.T) {
	var deletes atomic.Int32
	var status atomic.Int32
	status.Store(502)
	idrac := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/redfish/v1/Managers/iDRAC.Embedded.1/Jobs/JID_external":
			fmt.Fprint(w, `{"Id":"JID_external","JobState":"New"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/redfish/v1/Managers/iDRAC.Embedded.1/Oem/Dell/DellJobService/Actions/DellJobService.DeleteJobQueue":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body) != 1 || body["JobID"] != "JID_external" {
				t.Errorf("wrong job action payload: %v, %v", body, err)
				http.Error(w, "wrong target", 400)
				return
			}
			deletes.Add(1)
			w.WriteHeader(int(status.Load()))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer idrac.Close()
	db, router := testRouter(t, false, idrac.URL)
	mustExec(t, db, "INSERT INTO jobs(id,server_id,type,status) VALUES ('JID_external','test','firmware_update','queued')")
	remove := func(id, body string, want int) {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest("DELETE", "/api/v1/servers/test/jobs/idrac/"+id, strings.NewReader(body)))
		if rec.Code != want {
			t.Fatalf("%s: got %d want %d %s", id, rec.Code, want, rec.Body)
		}
	}
	const confirmed = `{"confirm_delete":true,"state":"New"}`
	remove("JID_external", `{"state":"New"}`, 400)
	remove("JID_external", `{"confirm_delete":true,"state":"Scheduled"}`, 409)
	remove("JID_CLEARALL", confirmed, 400)
	remove("jid_clearall_force", confirmed, 400)
	remove("..", confirmed, 400)
	if deletes.Load() != 0 {
		t.Fatal("unconfirmed deletion")
	}
	remove("JID_external", confirmed, 502)
	status.Store(200)
	remove("JID_external", confirmed, 204)
	var count int
	if err := db.Get(&count, "SELECT COUNT(*) FROM jobs"); err != nil || count != 1 || deletes.Load() != 2 {
		t.Fatalf("local jobs=%d remote deletes=%d err=%v", count, deletes.Load(), err)
	}
}

func TestClearQueueCannotEraseUnknownUploadAndDismissalIsAtomic(t *testing.T) {
	idrac := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || !strings.HasSuffix(r.URL.Path, ".DeleteJobQueue") {
			t.Error("unexpected remote mutation")
		}
		w.WriteHeader(204)
	}))
	defer idrac.Close()
	db, router := testRouter(t, false, idrac.URL)
	mustExec(t, db, `INSERT INTO jobs(id,server_id,type,status,payload,result) VALUES
		('unknown','test','firmware_update','running','{"catalog_path":"bios.exe"}','unknown')`)
	mustExec(t, db, `INSERT INTO firmware_uploads(job_id,previous_job_ids) VALUES ('unknown','{}')`)
	const jobs = "/api/v1/servers/test/jobs"
	if rec := request(t, router, "DELETE", jobs, nil); rec.Code != 200 {
		t.Fatal(rec.Body)
	}
	mustExec(t, db, `CREATE TRIGGER reject_retry BEFORE INSERT ON firmware_retries BEGIN SELECT RAISE(ABORT,'fixture'); END`)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest("POST", jobs+"/unknown/dismiss", strings.NewReader(`{"confirm_local_only":true}`)))
	var held int
	if err := db.Get(&held, `SELECT count(*) FROM jobs WHERE `+uncertainUploadSQL); err != nil || held != 1 || rec.Code != 500 {
		t.Fatalf("hold lost: held=%d dismissal=%d err=%v", held, rec.Code, err)
	}
}
