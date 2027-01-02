package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	idleLifetime = time.Hour
	maxLifetime  = 12 * time.Hour
)

// The store mutex protects membership only. A single session serializes refresh
// grants (including rotating refresh tokens) without blocking other users.
type oidcSession struct {
	mu                  sync.Mutex
	ctx                 context.Context
	cancel              context.CancelFunc
	timer               *time.Timer
	user                User
	nonce, refresh      string
	idle, expires, next time.Time
}

func (a *oidcAuth) createSession(c *gin.Context, s *oidcSession) bool {
	id := rand.Text() + rand.Text()
	key := sha256.Sum256([]byte(id))
	now := time.Now()
	s.idle, s.expires = now.Add(idleLifetime), now.Add(maxLifetime)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.removeLocked(cookieKey(c, sessionCookie))
	if len(a.sessions) >= 1000 {
		return false
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	a.sessions[key] = s
	s.timer = time.AfterFunc(idleLifetime, func() { a.expire(key) })
	setAuthCookie(c, sessionCookie, id, int(maxLifetime.Seconds()))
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
	if s.idle.Before(s.expires) {
		return s.idle
	}
	return s.expires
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
			c.Redirect(http.StatusSeeOther, "/login")
			c.Abort()
			return
		}
		c.Header("WWW-Authenticate", "OIDC")
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "sign-in required"})
		return
	}
	upgrade := len(r.Header.Values("Upgrade")) != 0
	if upgrade || (r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions) {
		if len(r.Header.Values("Origin")) != 1 || r.Header.Get("Origin") != a.cfg.PublicURL {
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

func (a *oidcAuth) logout(c *gin.Context) {
	a.mu.Lock()
	a.removeLocked(cookieKey(c, sessionCookie))
	delete(a.flows, cookieKey(c, flowCookie))
	a.mu.Unlock()
	// Other tabs may discover the closed session before Keycloak has
	// finished logout. Prevent them from silently signing back in.
	setAuthCookie(c, redirectCookie, "1", 60)
	setAuthCookie(c, sessionCookie, "", -1)
	setAuthCookie(c, flowCookie, "", -1)
	c.Redirect(http.StatusSeeOther, a.logoutURL)
}
