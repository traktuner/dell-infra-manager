package api

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"
	"github.com/dell-infra-manager/backend/config"
	"github.com/dell-infra-manager/backend/crypto"
	"github.com/dell-infra-manager/backend/database"
	"github.com/dell-infra-manager/backend/notifier"
	"github.com/gin-gonic/gin"
	"github.com/jmoiron/sqlx"
	"golang.org/x/crypto/ssh"
)

func testRouter(t *testing.T, auth bool, target string) (*sqlx.DB, *gin.Engine) {
	t.Helper()
	dir := t.TempDir()
	db, err := database.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if target != "" {
		host, portText, err := net.SplitHostPort(strings.TrimPrefix(target, "https://"))
		if err != nil {
			t.Fatal(err)
		}
		port, err := strconv.Atoi(portText)
		if err != nil {
			t.Fatal(err)
		}
		if err := crypto.Init(filepath.Join(dir, "test.key"), ""); err != nil {
			t.Fatal(err)
		}
		password, err := crypto.Encrypt("fixture")
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, `INSERT INTO servers (id, name, hostname, port, username, password)
			VALUES ('test', 'Fixture', ?, ?, 'fixture', ?)`, host, port, password)
		mustExec(t, db, `INSERT INTO server_cache (server_id) VALUES ('test')`)
	}
	cfg := &config.Config{
		Auth:    config.AuthConfig{Enabled: auth, UserHeader: "X-Test-User"},
		Polling: config.PollingConfig{BiosIntervalHours: 1},
	}
	hub := NewHub()
	router, err := NewRouter(db, hub, cfg, notifier.New(db), fstest.MapFS{})
	if err != nil {
		t.Fatal(err)
	}
	return db, router
}

func mustExec(t *testing.T, db *sqlx.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func request(t *testing.T, handler http.Handler, method, path string, headers http.Header) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if headers != nil {
		req.Header = headers
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestBrowserOriginAndEventsAuthentication(t *testing.T) {
	_, router := testRouter(t, true, "")
	identity := http.Header{"X-Test-User": {"fixture"}}
	foreign := identity.Clone()
	foreign.Set("Sec-Fetch-Site", "cross-site")
	if got := request(t, router, http.MethodPost, "/api/v1/servers", foreign).Code; got != http.StatusForbidden {
		t.Fatalf("cross-origin write: status %d, want 403", got)
	}
	if got := request(t, router, http.MethodPost, "/api/v1/servers", identity).Code; got != http.StatusBadRequest {
		t.Fatalf("first-party request should reach validation, got %d", got)
	}
	if got := request(t, router, http.MethodGet, "/healthz", nil).Code; got != http.StatusOK {
		t.Fatalf("health probe with auth enabled: status %d", got)
	}

	srv := httptest.NewServer(router)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for _, tc := range []struct {
		name    string
		headers http.Header
		want    int
	}{
		{name: "unauthenticated", want: 401},
		{name: "foreign origin", headers: http.Header{"X-Test-User": {"fixture"}, "Origin": {"https://foreign.invalid"}}, want: 403},
		{name: "same origin", headers: http.Header{"X-Test-User": {"fixture"}, "Origin": {srv.URL}}, want: 101},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, resp, _ := websocket.Dial(ctx, strings.Replace(srv.URL, "http:", "ws:", 1)+"/ws",
				&websocket.DialOptions{HTTPHeader: tc.headers})
			if conn != nil {
				defer conn.CloseNow()
			}
			if resp == nil || resp.StatusCode != tc.want {
				t.Fatalf("expected handshake status %d", tc.want)
			}
		})
	}
}

func TestDeleteJobsKeepsLocalRecordUntilIDRACAccepts(t *testing.T) {
	var remoteStatus atomic.Int32
	remoteStatus.Store(http.StatusBadGateway)
	var deletes, clears atomic.Int32
	idrac := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/redfish/v1/Managers/iDRAC.Embedded.1/Oem/Dell/DellJobService/Actions/DellJobService.DeleteJobQueue" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body) != 1 {
			t.Errorf("expected a single JobID: %v, %v", body, err)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		switch body["JobID"] {
		case "JID_fixture":
			deletes.Add(1)
		case "JID_CLEARALL":
			clears.Add(1)
		default:
			t.Errorf("wrong target %v", body)
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(int(remoteStatus.Load()))
	}))
	defer idrac.Close()
	db, router := testRouter(t, false, idrac.URL)
	create := func() {
		mustExec(t, db, `INSERT INTO jobs (id,server_id,type,status,idrac_job_id)
			VALUES ('job','test','firmware_update','running','/redfish/v1/TaskService/Tasks/JID_fixture')`)
	}
	count := func(want int) {
		var n int
		if err := db.Get(&n, "SELECT COUNT(*) FROM jobs"); err != nil || n != want {
			t.Fatalf("job count %d want %d, %v", n, want, err)
		}
	}
	create()
	const jobs = "/api/v1/servers/test/jobs"
	for _, endpoint := range []string{jobs + "/job", jobs} {
		if got := request(t, router, http.MethodDelete, endpoint, nil).Code; got != 502 {
			t.Fatalf("expected remote failure, got %d", got)
		}
		count(1)
	}
	release, ok := database.TryLockJobQueue("test")
	if !ok {
		t.Fatal("fixture could not reserve the iDRAC queue")
	}
	if got := request(t, router, http.MethodDelete, jobs, nil).Code; got != 409 {
		release()
		t.Fatalf("clear during upload: %d", got)
	}
	release()
	count(1)

	remoteStatus.Store(http.StatusAccepted)
	if got := request(t, router, http.MethodDelete, jobs+"/job", nil).Code; got != 502 {
		t.Fatalf("delete without remote confirmation: %d", got)
	}
	count(1)
	remoteStatus.Store(http.StatusNoContent)
	if got := request(t, router, http.MethodDelete, jobs+"/job", nil).Code; got != 204 {
		t.Fatalf("delete: %d", got)
	}
	count(0)
	create()
	if got := request(t, router, http.MethodDelete, jobs, nil).Code; got != 200 {
		t.Fatalf("clear: %d", got)
	}
	count(0)
	if deletes.Load() != 3 || clears.Load() != 2 {
		t.Fatalf("remote delete calls %d, clear calls %d", deletes.Load(), clears.Load())
	}
}

func TestBiosCacheExpiresAndStageInvalidatesBothEntries(t *testing.T) {
	var attributes, registry atomic.Int32
	idrac := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPatch:
			w.Header().Set("Location", "/redfish/v1/TaskService/Tasks/JID_bios")
			w.WriteHeader(http.StatusAccepted)
		case strings.HasSuffix(r.URL.Path, "/BiosRegistry"):
			registry.Add(1)
			_, _ = io.WriteString(w, `{"RegistryEntries":{"Attributes":[]}}`)
		default:
			_, _ = fmt.Fprintf(w, `{"Attributes":{"fixture":%d}}`, attributes.Add(1))
		}
	}))
	defer idrac.Close()
	db, router := testRouter(t, false, idrac.URL)
	const bios = "/api/v1/servers/test/bios"
	mustExec(t, db, `UPDATE server_cache SET bios_json='{}', bios_registry_json='{}'`)
	mustExec(t, db, `INSERT INTO bios_cache_metadata (server_id, bios_fetched_at, bios_registry_fetched_at)
		VALUES ('test', unixepoch()-7200, unixepoch()-7200)`)
	for i := 0; i < 2; i++ {
		for _, path := range []string{bios, bios + "/registry"} {
			if got := request(t, router, http.MethodGet, path, nil).Code; got != 200 {
				t.Fatalf("%s: %d", path, got)
			}
		}
	}
	if attributes.Load() != 1 || registry.Load() != 1 {
		t.Fatalf("expired cache was not refreshed once for each resource")
	}
	req := httptest.NewRequest(http.MethodPatch, bios+"/settings", strings.NewReader(`{"attributes":{"fixture":3}}`))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != 202 {
		t.Fatalf("stage BIOS change: %d", rec.Code)
	}
	request(t, router, http.MethodGet, bios, nil)
	request(t, router, http.MethodGet, bios+"/registry", nil)
	if attributes.Load() != 2 || registry.Load() != 2 {
		t.Fatalf("staging did not invalidate both BIOS caches")
	}
}

func TestSummaryOmitsUnrelatedCachePayload(t *testing.T) {
	db, router := testRouter(t, false, "127.0.0.1:1")
	mustExec(t, db, `UPDATE server_cache SET bios_registry_json=?, firmware_json='[{}]', system_json='{}', status='online'`, strings.Repeat("x", 2<<20))
	rec := request(t, router, http.MethodGet, "/api/v1/servers/test/summary", nil)
	var fields map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	t.Logf("summary response: %d bytes", rec.Body.Len())
	if len(fields) != 6 || fields["status"] != "online" || fields["system_json"] != "{}" || rec.Body.Len() > 200 {
		t.Fatalf("summary returned %d fields and %d bytes", len(fields), rec.Body.Len())
	}
}

func TestVNCTokenUsesHeadersAndIsExcludedFromAccessLog(t *testing.T) {
	var logs bytes.Buffer
	original := gin.DefaultWriter
	gin.DefaultWriter = &logs
	defer func() { gin.DefaultWriter = original }()
	db, router := testRouter(t, false, "127.0.0.1:1")
	encrypted, err := crypto.Encrypt("fixture")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "UPDATE servers SET vnc_password=?", encrypted)
	token := mintToken("test", encrypted)
	const endpoint = "/api/v1/servers/test/vnc/password"
	if got := request(t, router, http.MethodGet, endpoint+"?token="+token, nil).Code; got != 401 {
		t.Fatalf("query token accepted: %d", got)
	}
	rec := request(t, router, http.MethodGet, endpoint, http.Header{"X-Vnc-Token": {token}})
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("header token request: %d", rec.Code)
	}
	if strings.Contains(logs.String(), token) {
		t.Fatal("access log contained token")
	}
}

func newSSHSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func TestConsolePinsHostKey(t *testing.T) {
	db, _ := testRouter(t, false, "127.0.0.1:1")
	handler := NewConsoleHandler(db)
	first := newSSHSigner(t).PublicKey()
	if err := handler.hostKeyCallback(t.Context(), "test")("127.0.0.1:22", nil, first); err != nil {
		t.Fatal("first key should be accepted")
	}
	callback := NewConsoleHandler(db).hostKeyCallback(t.Context(), "test")
	if err := callback("127.0.0.1:22", nil, newSSHSigner(t).PublicKey()); err == nil {
		t.Fatal("changed key was accepted")
	}
	if err := callback("127.0.0.1:22", nil, first); err != nil {
		t.Fatal("pinned key should still be accepted")
	}
}

func TestConsoleForwardsResizeAndBinaryInput(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	db, _ := testRouter(t, false, listener.Addr().String())
	handler := NewConsoleHandler(db)
	_, handler.sshPort, _ = net.SplitHostPort(listener.Addr().String())
	router := gin.New()
	router.GET("/console/:id", handler.Connect)
	server := httptest.NewServer(router)
	defer server.Close()

	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(newSSHSigner(t))
	resizes := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		sshConn, channels, requests, err := ssh.NewServerConn(conn, cfg)
		if err != nil {
			return
		}
		defer sshConn.Close()
		go ssh.DiscardRequests(requests)
		for pending := range channels {
			channel, commands, err := pending.Accept()
			if err != nil {
				return
			}
			go func() {
				for command := range commands {
					if command.Type == "window-change" {
						resizes <- struct{}{}
					}
					_ = command.Reply(true, nil)
				}
			}()
			_, _ = io.Copy(channel, channel)
			_ = channel.Close()
		}
	}()
	defer func() {
		_ = listener.Close()
		select {
		case <-done:
		case <-time.After(4 * time.Second):
			t.Error("SSH fixture did not shut down")
		}
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/console/test", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	if err := ws.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":100,"rows":24}`)); err != nil {
		t.Fatal(err)
	}
	if err := ws.Write(ctx, websocket.MessageBinary, []byte("fixture input")); err != nil {
		t.Fatal(err)
	}
	kind, data, err := ws.Read(ctx)
	if err != nil || kind != websocket.MessageBinary || string(data) != "fixture input" {
		t.Fatalf("console input was not echoed, frame %d: %v", kind, err)
	}
	select {
	case <-resizes:
	case <-ctx.Done():
		t.Fatal("console did not forward resize")
	}
}

func TestApplianceRollbackWhenRestartFails(t *testing.T) {
	dir := t.TempDir()
	binary, previous := filepath.Join(dir, "binary"), filepath.Join(dir, "previous")
	script := filepath.Join(dir, "restart")
	for path, content := range map[string]string{
		binary:                           "candidate",
		previous:                         "original",
		script:                           restartScript("expected", binary, previous, 8080, filepath.Join(dir, "update.log")),
		filepath.Join(dir, "rc-service"): "#!/bin/sh\nexit 1\n",
		filepath.Join(dir, "wget"):       "#!/bin/sh\nexit 1\n",
		filepath.Join(dir, "sleep"):      "#!/bin/sh\nexit 0\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.CommandContext(t.Context(), "/bin/sh", script)
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
	if err := cmd.Run(); err == nil {
		t.Fatal("restart failure should exit unsuccessfully")
	}
	got, err := os.ReadFile(binary)
	if err != nil || string(got) != "original" {
		t.Fatalf("rollback failed: %v", err)
	}
}

func TestVNCWebSocketSelectsBinaryWithoutEchoingTheToken(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	tcpDone := make(chan struct{})
	go func() {
		defer close(tcpDone)
		conn, err := listener.Accept()
		if err == nil {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
			_, _ = io.Copy(conn, conn)
		}
	}()
	defer func() {
		_ = listener.Close()
		<-tcpDone
	}()
	db, router := testRouter(t, false, listener.Addr().String())
	encrypted, err := crypto.Encrypt("fixture")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "UPDATE servers SET vnc_password=?, vnc_port=port", encrypted)
	server := httptest.NewServer(router)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/api/v1/servers/test/vnc/proxy",
		&websocket.DialOptions{Subprotocols: []string{"binary", "vnc." + mintToken("test", encrypted)}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	if ws.Subprotocol() != "binary" {
		t.Fatal("proxy did not negotiate the binary protocol")
	}
	if err := ws.Write(ctx, websocket.MessageBinary, []byte("fixture frame")); err != nil {
		t.Fatal(err)
	}
	kind, data, err := ws.Read(ctx)
	if err != nil || kind != websocket.MessageBinary || string(data) != "fixture frame" {
		t.Fatalf("proxy did not return the binary frame, %v", err)
	}
}
