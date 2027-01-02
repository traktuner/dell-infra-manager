package api

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/gin-gonic/gin"
	"golang.org/x/oauth2"
)

type loginFlow struct {
	State, Nonce, Verifier string
	Expires                time.Time
	Index                  int
}

// Keep one counter per expiry minute, never a table of pending logins.
// A matching callback sets one bit per index, even on failure. Only the
// server can issue an index. The whole minute expires with its last cookie.
type loginMinute struct {
	issued int
	used   big.Int
}

func newFlowCipher() (cipher.AEAD, error) {
	var key [32]byte
	rand.Read(key[:])
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (a *oidcAuth) start(c *gin.Context) {
	flow := loginFlow{
		State:    rand.Text() + rand.Text(),
		Nonce:    rand.Text() + rand.Text(),
		Verifier: oauth2.GenerateVerifier(),
		Expires:  time.Now().Add(loginLifetime),
	}
	minute := flow.Expires.Unix() / 60
	a.mu.Lock()
	bucket := a.minutes[minute]
	if bucket == nil {
		bucket = &loginMinute{}
		a.minutes[minute] = bucket
		time.AfterFunc(time.Until(time.Unix((minute+1)*60, 0)), func() {
			a.mu.Lock()
			delete(a.minutes, minute)
			a.mu.Unlock()
		})
	}
	flow.Index = bucket.issued
	bucket.issued++
	a.mu.Unlock()

	data, err := json.Marshal(flow)
	if err != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	value := base64.RawURLEncoding.EncodeToString(a.seal.Seal(nil, nil, data, nil))
	setAuthCookie(c, flowCookie, value, int(loginLifetime.Seconds()))
	c.Redirect(http.StatusSeeOther, a.oauth.AuthCodeURL(flow.State, oidc.Nonce(flow.Nonce), oauth2.S256ChallengeOption(flow.Verifier)))
}

func (a *oidcAuth) openFlow(r *http.Request) (loginFlow, bool) {
	var flow loginFlow
	cookie, err := r.Cookie(flowCookie)
	if err != nil {
		return flow, false
	}
	data, err := base64.RawURLEncoding.Strict().DecodeString(cookie.Value)
	if err != nil {
		return flow, false
	}
	plain, err := a.seal.Open(nil, nil, data, nil)
	if err != nil || json.Unmarshal(plain, &flow) != nil {
		return flow, false
	}
	return flow, true
}

// A consumed flow can still be exchanging its code when the user signs out.
// The entry lets the logout cancel it, or remove the session it just created.
type callbackRun struct {
	cancelled bool
	session   [32]byte
}

// cancelCallback runs on logout for the flow cookie the browser still holds.
func (a *oidcAuth) cancelCallback(state string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if run := a.runs[state]; run != nil {
		run.cancelled = true
		a.removeLocked(run.session)
	}
}

func (a *oidcAuth) consume(flow loginFlow) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	bucket := a.minutes[flow.Expires.Unix()/60]
	if bucket == nil || !time.Now().Before(flow.Expires) || bucket.used.Bit(flow.Index) != 0 {
		return false
	}
	bucket.used.SetBit(&bucket.used, flow.Index, 1)
	a.runs[flow.State] = &callbackRun{}
	time.AfterFunc(time.Until(flow.Expires)+time.Minute, func() {
		a.mu.Lock()
		delete(a.runs, flow.State)
		a.mu.Unlock()
	})
	return true
}
