package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/dell-infra-manager/backend/config"
	"github.com/gin-gonic/gin"
	"golang.org/x/oauth2"
)

const (
	callbackPath   = "/api/auth/oidc/callback"
	flowCookie     = "__Host-dim_login"
	sessionCookie  = "__Host-dim_session"
	redirectCookie = "__Host-dim_redirect"
	loginLifetime  = 10 * time.Minute
)

type loginFlow struct {
	state, nonce, verifier string
	expires                time.Time
}

type oidcAuth struct {
	cfg       *config.OIDCConfig
	client    *http.Client
	oauth     oauth2.Config
	verifier  *oidc.IDTokenVerifier
	logoutURL string

	mu       sync.Mutex
	flows    map[[32]byte]loginFlow
	sessions map[[32]byte]*oidcSession
}

func newOIDC(cfg *config.OIDCConfig, transport http.RoundTripper) (*oidcAuth, error) {
	a := &oidcAuth{
		cfg: cfg,
		client: &http.Client{Transport: transport, Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		flows: make(map[[32]byte]loginFlow), sessions: make(map[[32]byte]*oidcSession),
	}
	provider, err := oidc.NewProvider(oidc.ClientContext(context.Background(), a.client), cfg.Issuer)
	if err != nil {
		return nil, errors.New("OIDC discovery failed")
	}
	var metadata struct {
		Keys   string `json:"jwks_uri"`
		Logout string `json:"end_session_endpoint"`
	}
	if err := provider.Claims(&metadata); err != nil {
		return nil, errors.New("invalid OIDC metadata")
	}
	endpoint := provider.Endpoint()
	issuer, err := url.Parse(cfg.Issuer)
	if err != nil {
		return nil, errors.New("invalid OIDC issuer")
	}
	for _, raw := range []string{endpoint.AuthURL, endpoint.TokenURL, metadata.Keys, metadata.Logout} {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Host != issuer.Host || u.User != nil || u.Fragment != "" {
			return nil, errors.New("missing or untrusted Keycloak endpoint")
		}
	}
	endpoint.AuthStyle = oauth2.AuthStyleInHeader
	a.oauth = oauth2.Config{
		Endpoint: endpoint, ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret,
		RedirectURL: cfg.PublicURL + callbackPath, Scopes: []string{oidc.ScopeOpenID, "profile", "email"},
	}
	a.verifier = provider.Verifier(&oidc.Config{ClientID: cfg.ClientID})
	logout, _ := url.Parse(metadata.Logout)
	q := logout.Query()
	q.Set("client_id", cfg.ClientID)
	q.Set("post_logout_redirect_uri", cfg.PublicURL+"/login?signed_out=1")
	logout.RawQuery = q.Encode()
	a.logoutURL = logout.String()
	return a, nil
}

func setAuthCookie(c *gin.Context, name, value string, age int) {
	http.SetCookie(c.Writer, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: age,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
}

func cookieKey(c *gin.Context, name string) [32]byte {
	cookie, err := c.Request.Cookie(name)
	if err != nil {
		return [32]byte{}
	}
	return sha256.Sum256([]byte(cookie.Value))
}

var loginPage = template.Must(template.New("login").Parse(`<!doctype html>
<html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Sign in · iDRAC Manager</title>
<style>body{background:#09090b;color:#fafafa;font:1rem system-ui;display:grid;place-items:center;min-height:90vh}
main{padding:1.75rem;background:#18181b;border:1px solid #3f3f46;border-radius:1rem;max-width:22rem}
h1{font-size:1.4rem;margin-top:0}p{color:#d4d4d8}a{display:block;text-align:center;padding:.85rem 1rem;border-radius:.5rem;background:#1d4ed8;color:white;text-decoration:none;overflow-wrap:anywhere}</style>
<main><h1>iDRAC Manager</h1><p>{{.Message}}</p><a href="/api/auth/oidc/login">{{.Label}}</a></main></html>`))

func (a *oidcAuth) login(c *gin.Context) {
	msg := "Sign in to manage your servers."
	switch {
	case c.Query("error") != "":
		msg = "Sign-in failed. Check your access or try again."
	case c.Query("signed_out") != "":
		msg = "You have signed out."
	case a.cfg.AutoRedirect:
		// Avoid a redirect loop if the IdP succeeds but the session does not stick.
		if _, err := c.Request.Cookie(redirectCookie); err != nil {
			setAuthCookie(c, redirectCookie, "1", 60)
			c.Redirect(http.StatusSeeOther, "/api/auth/oidc/login")
			return
		}
	}
	c.Header("Content-Type", "text/html; charset=utf-8")
	_ = loginPage.Execute(c.Writer, gin.H{"Message": msg, "Label": a.cfg.ButtonLabel})
}

func (a *oidcAuth) start(c *gin.Context) {
	now := time.Now()
	flow := loginFlow{
		state:    rand.Text() + rand.Text(),
		nonce:    rand.Text() + rand.Text(),
		verifier: oauth2.GenerateVerifier(),
		expires:  now.Add(loginLifetime),
	}
	id := rand.Text() + rand.Text()
	a.mu.Lock()
	for k, f := range a.flows {
		if !now.Before(f.expires) {
			delete(a.flows, k)
		}
	}
	delete(a.flows, cookieKey(c, flowCookie))
	if len(a.flows) >= 2000 {
		a.mu.Unlock()
		c.AbortWithStatus(http.StatusTooManyRequests)
		return
	}
	a.flows[sha256.Sum256([]byte(id))] = flow
	a.mu.Unlock()
	setAuthCookie(c, flowCookie, id, int(loginLifetime.Seconds()))
	c.Redirect(http.StatusSeeOther, a.oauth.AuthCodeURL(flow.state, oidc.Nonce(flow.nonce), oauth2.S256ChallengeOption(flow.verifier)))
}

func (a *oidcAuth) callback(c *gin.Context) {
	c.Header("Referrer-Policy", "no-referrer")
	key := cookieKey(c, flowCookie)
	q := c.Request.URL.Query()
	a.mu.Lock()
	flow, ok := a.flows[key]
	valid := ok && time.Now().Before(flow.expires) && len(q["state"]) == 1 && q.Get("state") == flow.state &&
		(q.Get("code") != "" || q.Has("error"))
	if valid {
		delete(a.flows, key)
	}
	a.mu.Unlock()
	fail := func() { c.Redirect(http.StatusSeeOther, "/login?error=1") }
	if !valid {
		fail()
		return
	}
	setAuthCookie(c, flowCookie, "", -1)
	if q.Has("error") || len(q["code"]) != 1 || (q.Has("iss") && (len(q["iss"]) != 1 || q.Get("iss") != a.cfg.Issuer)) {
		fail()
		return
	}
	ctx := oidc.ClientContext(c.Request.Context(), a.client)
	token, err := a.oauth.Exchange(ctx, q.Get("code"), oauth2.VerifierOption(flow.verifier))
	if err != nil {
		fail()
		return
	}
	user, err := a.verify(ctx, token, flow.nonce, false)
	if err != nil {
		fail()
		return
	}
	// Require a working refresh grant and group mapper before admitting a user.
	s := &oidcSession{user: user, nonce: flow.nonce, refresh: token.RefreshToken}
	if !a.refresh(ctx, s) || !a.createSession(c, s) {
		fail()
		return
	}
	c.Redirect(http.StatusSeeOther, "/")
}

func (a *oidcAuth) verify(ctx context.Context, token *oauth2.Token, nonce string, refresh bool) (User, error) {
	denied := errors.New("invalid OIDC identity or missing group")
	raw, _ := token.Extra("id_token").(string)
	id, err := a.verifier.Verify(ctx, raw)
	if err != nil || id.Subject == "" || (id.Nonce != nonce && !(refresh && id.Nonce == "")) {
		return User{}, denied
	}
	var claims struct {
		Email           string   `json:"email"`
		Name            string   `json:"name"`
		Username        string   `json:"preferred_username"`
		Groups          []string `json:"groups"`
		AuthorizedParty string   `json:"azp"`
	}
	if id.Claims(&claims) != nil || (claims.AuthorizedParty != "" && claims.AuthorizedParty != a.cfg.ClientID) ||
		(len(id.Audience) > 1 && claims.AuthorizedParty == "") {
		return User{}, denied
	}
	for _, group := range claims.Groups {
		for _, allowed := range a.cfg.AllowedGroups {
			if group == allowed || (!strings.HasPrefix(allowed, "/") && group == "/"+allowed) {
				email := claims.Email
				if email == "" {
					email = claims.Username
				}
				if email == "" {
					email = id.Subject
				}
				return User{Subject: id.Subject, Email: email, Name: claims.Name, Groups: claims.Groups}, nil
			}
		}
	}
	return User{}, denied
}

func (a *oidcAuth) refresh(ctx context.Context, s *oidcSession) bool {
	// Supplying only the refresh token forces a grant even before access expiry.
	ctx = oidc.ClientContext(ctx, a.client)
	token, err := a.oauth.TokenSource(ctx, &oauth2.Token{RefreshToken: s.refresh}).Token()
	if err != nil || token.RefreshToken == "" {
		return false
	}
	user, err := a.verify(ctx, token, s.nonce, true)
	if err != nil || user.Subject != s.user.Subject {
		return false
	}
	s.user, s.refresh, s.next = user, token.RefreshToken, time.Now().Add(5*time.Minute)
	return true
}
