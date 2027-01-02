package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/gin-gonic/gin"
)

const (
	idleLifetime = time.Hour
	maxLifetime  = 12 * time.Hour
	recheckGrace = 5 * time.Minute
	recheckRetry = 15 * time.Second
)

// The token and JWKS libraries can discard the underlying network error.
// Observe HTTP failures at the source, isolated to this session's serialized
// check. The verifier may fetch signing keys on a separate goroutine.
type checkTransport struct {
	base      http.RoundTripper
	transient atomic.Bool
}

func (t *checkTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(r)
	if err != nil || resp.StatusCode >= 500 && resp.StatusCode < 600 {
		t.transient.Store(true)
	} else if resp.StatusCode == http.StatusOK {
		resp.Body = &checkBody{resp.Body, &t.transient}
	}
	return resp, err
}

type checkBody struct {
	io.ReadCloser
	transient *atomic.Bool
}

func (b *checkBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		b.transient.Store(true)
	}
	return n, err
}

// The store mutex protects membership only. A single session serializes refresh
// grants (including rotating refresh tokens) without blocking other users.
type oidcSession struct {
	mu                  sync.Mutex
	ctx                 context.Context
	cancel              context.CancelFunc
	timer               *time.Timer
	user                User
	client              http.Client
	transport           checkTransport
	verifier            *oidc.IDTokenVerifier
	graceUntil          time.Time
	nonce, refresh      string
	idle, expires, next time.Time
}

func (a *oidcAuth) createSession(c *gin.Context, s *oidcSession, epoch uint64) bool {
	id := rand.Text() + rand.Text()
	key := sha256.Sum256([]byte(id))
	now := time.Now()
	s.idle, s.expires = now.Add(idleLifetime), now.Add(maxLifetime)
	a.mu.Lock()
	defer a.mu.Unlock()
	// The user signed out while this sign-in was running.
	if epoch != a.epoch {
		return false
	}
	a.removeLocked(cookieKey(c, sessionCookie))
	if len(a.sessions) >= 1000 {
		return false
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	a.sessions[key] = s
	a.issued[key] = true
	s.timer = time.AfterFunc(idleLifetime, func() { a.expire(key) })
	setAuthCookie(c, sessionCookie, id, int(maxLifetime.Seconds()))
	// Remember this browser even after the absolute session cookie expires.
	setAuthCookie(c, redirectCookie, "signed_in", 0)
	return true
}

func (a *oidcAuth) removeLocked(key [32]byte) {
	if s := a.sessions[key]; s != nil {
		delete(a.sessions, key)
		s.timer.Stop()
		s.cancel()
	}
}

func (a *oidcAuth) lookup(key [32]byte) *oidcSession {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessions[key]
}

func (a *oidcAuth) expire(key [32]byte) {
	s := a.lookup(key)
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if s.ctx.Err() != nil {
		return
	}
	if d := time.Until(s.deadline()); d > 0 {
		s.timer.Reset(d)
		return
	}
	a.removeLocked(key)
}

func (s *oidcSession) deadline() time.Time {
	end := s.expires
	if s.idle.Before(end) {
		end = s.idle
	}
	if !s.graceUntil.IsZero() && s.graceUntil.Before(end) {
		end = s.graceUntil
	}
	return end
}

func (a *oidcAuth) check(key [32]byte, s *oidcSession, touch bool) (User, time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return User{}, 0, false
	}
	now := time.Now()
	valid := now.Before(s.deadline())
	if valid && !now.Before(s.next) {
		ctx, cancel := context.WithDeadline(s.ctx, s.deadline())
		valid = a.refresh(ctx, s)
		cancel()
		now = time.Now()
		if valid && now.Before(s.deadline()) {
			s.graceUntil = time.Time{}
		} else if !valid && s.transport.transient.Load() {
			if s.graceUntil.IsZero() {
				// Anchor to the scheduled check. Neither retries nor activity
				// may extend the lifetime of a stale group decision.
				s.graceUntil = s.next.Add(recheckGrace)
				a.mu.Lock()
				if s.ctx.Err() == nil {
					s.timer.Reset(time.Until(s.deadline()))
				}
				a.mu.Unlock()
			}
			s.next = now.Add(recheckRetry)
			valid = true
		}
	}
	if !valid || !now.Before(s.deadline()) || s.ctx.Err() != nil {
		a.mu.Lock()
		a.removeLocked(key)
		a.mu.Unlock()
		return User{}, 0, false
	}
	if touch {
		s.idle = now.Add(idleLifetime)
	}
	return s.user, min(time.Until(s.next), time.Until(s.deadline())), true
}

// An open event stream or console must not keep an idle browser signed in.
// Logout cancels all streams immediately, even while a refresh is in flight.
func (a *oidcAuth) watch(ctx context.Context, key [32]byte, s *oidcSession, delay time.Duration) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			_, next, ok := a.check(key, s, false)
			if !ok {
				return
			}
			timer.Reset(next)
		}
	}
}

func (a *oidcAuth) guard(c *gin.Context) {
	key := cookieKey(c, sessionCookie)
	s := a.lookup(key)
	var user User
	var delay time.Duration
	var ok bool
	if s != nil {
		user, delay, ok = a.check(key, s, true)
	}
	r := c.Request
	if !ok {
		if c.FullPath() == "" && r.Method == http.MethodGet && !strings.HasPrefix(r.URL.Path, "/api/") &&
			(r.URL.Path == "/" || strings.Contains(r.Header.Get("Accept"), "text/html")) {
			target := "/login"
			if _, err := r.Cookie(sessionCookie); err == nil {
				target = "/login?expired=1"
			}
			c.Redirect(http.StatusSeeOther, target)
			c.Abort()
			return
		}
		c.Header("WWW-Authenticate", "OIDC")
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "sign-in required"})
		return
	}
	upgrade := len(r.Header.Values("Upgrade")) != 0
	if upgrade || (r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions) {
		if !a.sameOrigin(r) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "same-origin request required"})
			return
		}
	}
	if upgrade {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		stop := context.AfterFunc(s.ctx, cancel)
		defer stop()
		c.Request = r.WithContext(ctx)
		go a.watch(ctx, key, s, delay)
	}
	c.Set(ctxUserKey, &user)
	c.Next()
}

func (a *oidcAuth) sameOrigin(r *http.Request) bool {
	return len(r.Header.Values("Origin")) == 1 && r.Header.Get("Origin") == a.cfg.PublicURL
}

func (a *oidcAuth) logout(c *gin.Context) {
	if !a.sameOrigin(c.Request) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "same-origin request required"})
		return
	}
	key := cookieKey(c, sessionCookie)
	a.mu.Lock()
	s := a.sessions[key]
	a.removeLocked(key)
	if a.issued[key] {
		// Sign out everywhere, including a sign-in still on its way.
		a.epoch++
		for other := range a.sessions {
			a.removeLocked(other)
		}
	}
	a.mu.Unlock()
	if s != nil {
		s.mu.Lock()
		user := s.user
		s.mu.Unlock()
		c.Set(ctxUserKey, &user)
		auditRequest(c)
	}
	if flow, ok := a.openFlow(c.Request); ok {
		a.consume(flow)
	}
	// Other tabs may discover the closed session before Keycloak has
	// finished logout. Prevent them from silently signing back in.
	setAuthCookie(c, redirectCookie, "1", 60)
	setAuthCookie(c, sessionCookie, "", -1)
	setAuthCookie(c, flowCookie, "", -1)
	c.Redirect(http.StatusSeeOther, a.logoutURL)
}
