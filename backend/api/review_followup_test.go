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
		{"gone-active", "running", 204, 0},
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
