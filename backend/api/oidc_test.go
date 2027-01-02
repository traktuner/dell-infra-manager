package api

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"
	"github.com/dell-infra-manager/backend/config"
	"github.com/dell-infra-manager/backend/database"
	"github.com/dell-infra-manager/backend/notifier"
	"github.com/gin-gonic/gin"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/jmoiron/sqlx"
	"golang.org/x/oauth2"
)

const appOrigin = "https://manager.example"

// Exercise discovery, JWKS, PKCE, client authentication, signed ID tokens
// and refresh through a real loopback TLS server.
type oidcFixture struct {
	db                      *sqlx.DB
	router                  *gin.Engine
	auth                    *oidcAuth
	mu                      sync.Mutex
	nonce, challenge, fault string
	grants                  int
}

func signingKey(t *testing.T) (jose.Signer, jose.JSONWebKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return signer, jose.JSONWebKey{Key: &key.PublicKey, Algorithm: "ES256", Use: "sig"}
}

func newFixture(t *testing.T) *oidcFixture {
	t.Helper()
	f := &oidcFixture{}
	signer, key := signingKey(t)
	other, _ := signingKey(t)
	secret := rand.Text()
	mux := http.NewServeMux()
	idp := httptest.NewTLSServer(mux)
	t.Cleanup(idp.Close)
	issuer := idp.URL
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(gin.H{"issuer": issuer, "authorization_endpoint": issuer + "/auth",
			"token_endpoint": issuer + "/token", "jwks_uri": issuer + "/keys", "end_session_endpoint": issuer + "/logout",
			"id_token_signing_alg_values_supported": []string{"ES256"}})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{key}})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.grants++
		id, pw, ok := r.BasicAuth()
		refresh := r.FormValue("grant_type") == "refresh_token"
		if !ok || id != "manager" || pw != secret ||
			(refresh && r.FormValue("refresh_token") != "refresh") ||
			(!refresh && (r.FormValue("grant_type") != "authorization_code" || r.FormValue("code") != "fixture" ||
				r.FormValue("redirect_uri") != appOrigin+callbackPath || oauth2.S256ChallengeFromVerifier(r.FormValue("code_verifier")) != f.challenge)) {
			t.Error("invalid token request")
			w.WriteHeader(400)
			return
		}
		if refresh && f.fault == "refused" {
			w.WriteHeader(400)
			return
		}
		claims := map[string]any{"iss": issuer, "aud": "manager", "sub": "stable-id", "email": "alice@example.org", "groups": []string{"/admins"},
			"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()}
		if !refresh {
			claims["nonce"] = f.nonce
		}
		sign := signer
		switch f.fault {
		case "nonce":
			if !refresh {
				claims["nonce"] = "wrong"
			}
		case "group":
			if !refresh {
				claims["groups"] = []string{"/other/admins"}
			}
		case "revoked":
			if refresh {
				delete(claims, "groups")
			}
		case "subject":
			if refresh {
				claims["sub"] = "bob"
			}
		case "signature":
			sign = other
		case "issuer":
			claims["iss"] = "https://other.invalid"
		case "audience":
			claims["aud"] = "other"
		case "expired":
			claims["exp"] = time.Now().Add(-time.Hour).Unix()
		}
		raw, err := jwt.Signed(sign).Claims(claims).Serialize()
		if err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		reply := gin.H{"access_token": "access", "refresh_token": "refresh", "id_token": raw, "token_type": "Bearer", "expires_in": 3600}
		if f.fault == "no refresh" {
			delete(reply, "refresh_token")
		}
		if refresh && f.fault == "missing ID" {
			delete(reply, "id_token")
		}
		_ = json.NewEncoder(w).Encode(reply)
	})
	cfg := &config.Config{Auth: config.AuthConfig{OIDC: &config.OIDCConfig{PublicURL: appOrigin, Issuer: issuer, ClientID: "manager",
		ClientSecret: secret, AllowedGroups: []string{"admins"}, ButtonLabel: "Sign in <SSO>"}}}
	db, err := database.Open(filepath.Join(t.TempDir(), "oidc.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	f.db = db
	static := fstest.MapFS{"frontend/dist/index.html": &fstest.MapFile{Data: []byte("private SPA")}}
	f.router, f.auth, err = newRouter(db, NewHub(), cfg, notifier.New(db), static, idp.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		f.auth.mu.Lock()
		defer f.auth.mu.Unlock()
		for key := range f.auth.sessions {
			f.auth.removeLocked(key)
		}
	})
	return f
}

func (f *oidcFixture) do(method, path, cookie, origin string) *httptest.ResponseRecorder {
	headers := http.Header{"X-Auth-Request-Email": {"forged@example.org"}}
	if cookie != "" {
		headers.Set("Cookie", cookie)
	}
	if origin != "" {
		headers.Set("Origin", origin)
	}
	r := httptest.NewRequest(method, appOrigin+path, nil)
	r.Header = headers
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, r)
	return rec
}

func getCookie(t *testing.T, rec *httptest.ResponseRecorder, name string) string {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == name {
			if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Domain != "" || c.Value == "" {
				t.Fatal("unsafe cookie")
			}
			return c.Name + "=" + c.Value
		}
	}
	t.Fatalf("no %s cookie", name)
	return ""
}

func (f *oidcFixture) begin(t *testing.T) (string, string) {
	t.Helper()
	rec := f.do("GET", "/api/auth/oidc/login", "", "")
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || rec.Code != 303 {
		t.Fatal("login redirect failed")
	}
	q := loc.Query()
	if loc.Scheme+"://"+loc.Host+loc.Path != f.auth.cfg.Issuer+"/auth" || q.Get("response_type") != "code" || q.Get("state") == "" ||
		q.Get("nonce") == "" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("redirect_uri") != appOrigin+callbackPath {
		t.Fatal("invalid authorization request")
	}
	f.mu.Lock()
	f.nonce, f.challenge = q.Get("nonce"), q.Get("code_challenge")
	f.mu.Unlock()
	return getCookie(t, rec, flowCookie), callbackPath + "?code=fixture&state=" + url.QueryEscape(q.Get("state"))
}

func (f *oidcFixture) login(t *testing.T) (string, *oidcSession) {
	t.Helper()
	flow, path := f.begin(t)
	rec := f.do("GET", path, flow, "")
	if rec.Code != 303 || rec.Header().Get("Location") != "/" {
		t.Fatal("login failed")
	}
	cookie := getCookie(t, rec, sessionCookie)
	s := f.auth.lookup(sha256.Sum256([]byte(strings.TrimPrefix(cookie, sessionCookie+"="))))
	if s == nil {
		t.Fatal("missing server session")
	}
	return cookie, s
}

func TestOIDCRouteInventory(t *testing.T) {
	f := newFixture(t)
	public := map[string]bool{"GET /healthz": true, "GET /login": true, "GET /api/auth/oidc/login": true, "GET /api/auth/oidc/callback": true}
	count := 0
	for _, route := range f.router.Routes() {
		name := route.Method + " " + route.Path
		if public[name] {
			delete(public, name)
			continue
		}
		path := strings.Split(route.Path, "/")
		for i, segment := range path {
			if strings.HasPrefix(segment, ":") || strings.HasPrefix(segment, "*") {
				path[i] = "fixture"
			}
		}
		rec := f.do(route.Method, strings.Join(path, "/"), "", appOrigin)
		if rec.Code != 401 || rec.Header().Get("WWW-Authenticate") != "OIDC" {
			t.Fatalf("%s escaped session guard (status %d)", name, rec.Code)
		}
		count++
	}
	if len(public) > 0 || count == 0 {
		t.Fatal("route inventory incomplete")
	}
	t.Logf("%d guarded routes, 4 public GETs", count)
	for _, path := range []string{"/_app/main.js", "/download", "/api/v1/unknown"} {
		if f.do("GET", path, "", "").Code != 401 {
			t.Errorf("unprotected fallback %s", path)
		}
	}
	if f.do("GET", "/healthz", "", "").Code != 200 || f.do("GET", "/", "", "").Header().Get("Location") != "/login" {
		t.Fatal("health or SPA redirect failed")
	}
}

func TestOIDCDenials(t *testing.T) {
	f := newFixture(t)
	flow, path := f.begin(t)
	denied := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Header().Get("Location") != "/login?error=1" || len(f.auth.sessions) != 0 {
			t.Fatal("unexpected access")
		}
	}
	denied(t, f.do("GET", path+"wrong", flow, ""))
	denied(t, f.do("GET", path, flow+"wrong", ""))
	denied(t, f.do("GET", path+"&iss=https://wrong.invalid", flow, ""))
	denied(t, f.do("GET", path, flow, ""))
	f.mu.Lock()
	grants := f.grants
	f.mu.Unlock()
	if grants != 0 {
		t.Fatal("invalid flow reached token endpoint")
	}
	for _, fault := range []string{"group", "nonce", "signature", "issuer", "audience", "expired", "no refresh", "missing ID", "subject", "revoked", "refused"} {
		t.Run(fault, func(t *testing.T) {
			f.mu.Lock()
			f.fault = fault
			f.mu.Unlock()
			flow, path := f.begin(t)
			denied(t, f.do("GET", path, flow, ""))
		})
	}
}

func TestOIDCAccessAndAudit(t *testing.T) {
	f := newFixture(t)
	page := f.do("GET", "/login", "", "")
	if page.Code != 200 || !strings.Contains(page.Body.String(), "Sign in &lt;SSO&gt;") {
		t.Fatal("login button missing")
	}
	f.auth.cfg.AutoRedirect = true
	if f.do("GET", "/login", "", "").Code != 303 || f.do("GET", "/login?error=1", "", "").Code != 200 ||
		f.do("GET", "/login?signed_out=1", "", "").Code != 200 {
		t.Fatal("auto redirect loop")
	}
	flow, path := f.begin(t)
	rec := f.do("GET", path, flow, "")
	cookie := getCookie(t, rec, sessionCookie)
	if f.do("GET", path, flow, "").Header().Get("Location") != "/login?error=1" {
		t.Fatal("accepted replay")
	}
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)
	rec = f.do("GET", "/api/v1/me", cookie, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"auth_enabled":true`) || !strings.Contains(rec.Body.String(), `"oidc":true`) ||
		!strings.Contains(rec.Body.String(), "alice@example.org") || strings.Contains(rec.Body.String(), "forged") {
		t.Error("wrong user")
	}
	if f.do("GET", "/api/v1/me", cookie+"x", "").Code != 401 {
		t.Error("accepted tampered session")
	}
	spa := f.do("GET", "/", cookie, "")
	if spa.Body.String() != "private SPA" || spa.Header().Get("Referrer-Policy") != "same-origin" {
		t.Error("SPA not served")
	}
	const hostKey = "/api/v1/servers/test/console/host-key"
	if f.do("GET", hostKey, cookie, "").Code != 404 || f.do("DELETE", hostKey, cookie, appOrigin).Code != 400 {
		t.Error("host key handlers inaccessible")
	}
	if !strings.Contains(logs.String(), `audit user="alice@example.org" sub="stable-id" method=DELETE route="/api/v1/servers/:id/console/host-key" server="test"`) ||
		strings.Contains(logs.String(), cookie) {
		t.Error("incorrect audit trail")
	}
	for _, origin := range []string{"", "http://manager.example", "https://other.invalid"} {
		if f.do("POST", "/api/auth/logout", cookie, origin).Code != 403 {
			t.Error("accepted unsafe logout")
		}
	}
	if f.do("GET", "/api/v1/me", cookie, "").Code != 200 {
		t.Fatal("CSRF attempt ended session")
	}
}

func TestOIDCSessionRecheck(t *testing.T) {
	f := newFixture(t)
	for _, fault := range []string{"idle", "absolute", "revoked", "subject", "refused", "missing ID", "signature"} {
		t.Run(fault, func(t *testing.T) {
			cookie, s := f.login(t)
			f.mu.Lock()
			f.fault = fault
			f.mu.Unlock()
			s.mu.Lock()
			switch fault {
			case "idle":
				s.idle = time.Now()
			case "absolute":
				s.expires = time.Now()
			default:
				s.next = time.Now()
			}
			s.mu.Unlock()
			if f.do("GET", "/api/v1/me", cookie, "").Code != 401 {
				t.Error("stale session allowed")
			}
			f.mu.Lock()
			f.fault = ""
			f.mu.Unlock()
			if f.do("GET", "/api/v1/me", cookie, "").Code != 401 {
				t.Error("session resurrected")
			}
		})
	}
	cookie, s := f.login(t)
	s.mu.Lock()
	s.next = time.Now()
	s.mu.Unlock()
	f.mu.Lock()
	before := f.grants
	f.mu.Unlock()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if f.do("GET", "/api/v1/me", cookie, "").Code != 200 {
				t.Error("parallel access denied")
			}
		})
	}
	wg.Wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.grants != before+1 {
		t.Error("refresh was not serialized")
	}
}

func TestOIDCWebSocketLogout(t *testing.T) {
	f := newFixture(t)
	cookie, _ := f.login(t)
	server := httptest.NewServer(f.router)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dial := func(origin string) (*websocket.Conn, *http.Response, error) {
		return websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws", &websocket.DialOptions{
			Host: "manager.example", HTTPHeader: http.Header{"Cookie": {cookie}, "Origin": {origin}}})
	}
	for _, origin := range []string{"https://foreign.invalid", "", "http://manager.example"} {
		if conn, resp, _ := dial(origin); conn != nil || resp == nil || resp.StatusCode != 403 {
			t.Fatal("bad websocket origin not refused")
		}
	}
	conn, _, err := dial(appOrigin)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	rec := f.do("POST", "/api/auth/logout", cookie, appOrigin)
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || rec.Code != 303 || !strings.HasPrefix(loc.String(), f.auth.cfg.Issuer+"/logout?") ||
		loc.Query().Get("post_logout_redirect_uri") != appOrigin+"/login?signed_out=1" || loc.Query().Get("client_id") != "manager" ||
		loc.Query().Has("id_token_hint") || f.do("GET", "/api/v1/me", cookie, "").Code != 401 {
		t.Fatal("logout failed")
	}
	if _, _, err := conn.Read(ctx); err == nil || ctx.Err() != nil {
		t.Fatal("session logout did not close WebSocket")
	}
}

func TestOIDCKVMClosesOnGroupLoss(t *testing.T) {
	f := newFixture(t)
	cookie, s := f.login(t)
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	deadline := time.Now().Add(5 * time.Second)
	_ = ln.SetDeadline(deadline)
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()
	password := rand.Text()
	mustExec(t, f.db, `INSERT INTO servers (id,name,hostname,port,username,password,vnc_port,vnc_password)
		VALUES ('test','fixture','127.0.0.1',443,'fixture','fixture',?,?)`, ln.Addr().(*net.TCPAddr).Port, password)
	server := httptest.NewServer(f.router)
	defer server.Close()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/api/v1/servers/test/vnc/proxy",
		&websocket.DialOptions{Host: "manager.example", HTTPHeader: http.Header{"Cookie": {cookie}, "Origin": {appOrigin}},
			Subprotocols: []string{"binary", "vnc." + mintToken("test", password)}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	peer, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	_ = peer.SetDeadline(deadline)
	if err := ws.Write(ctx, websocket.MessageBinary, []byte("ok")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2)
	if _, err := io.ReadFull(peer, buf); err != nil || string(buf) != "ok" {
		t.Fatal("KVM did not forward data")
	}
	f.mu.Lock()
	f.fault = "revoked"
	f.mu.Unlock()
	s.mu.Lock()
	s.next = time.Now()
	s.mu.Unlock()
	if f.do("GET", "/api/v1/me", cookie, "").Code != 401 {
		t.Fatal("group loss not enforced")
	}
	if _, err := peer.Read(buf); err != io.EOF {
		t.Fatalf("KVM TCP tunnel still open: %v", err)
	}
	if _, _, err := ws.Read(ctx); err == nil || ctx.Err() != nil {
		t.Fatal("KVM websocket still open")
	}
}

func TestOIDCStartupFailsClosed(t *testing.T) {
	cfg := &config.Config{Auth: config.AuthConfig{Enabled: true, OIDC: &config.OIDCConfig{}}}
	if r, err := NewRouter(nil, nil, cfg, nil, nil); err == nil || r != nil {
		t.Fatal("accepted conflicting modes")
	}
	cfg.Auth.Enabled = false
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	cfg.Auth.OIDC.Issuer = server.URL
	if r, _, err := newRouter(nil, nil, cfg, nil, nil, server.Client().Transport); err == nil || r != nil {
		t.Fatal("continued after failed discovery")
	}
}
