package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/ssh"
)

type consoleHostKey struct {
	Fingerprint string `db:"fingerprint"`
	KeyType     string `db:"key_type"`
}

type hostKeyChange struct {
	OldFingerprint string `json:"old_fingerprint" binding:"required"`
	NewFingerprint string `json:"new_fingerprint" binding:"required"`
}

func (h *ConsoleHandler) loadHostKey(ctx context.Context, id, address string) (consoleHostKey, error) {
	var pin consoleHostKey
	err := h.db.GetContext(ctx, &pin, `SELECT fingerprint, key_type FROM console_host_keys WHERE server_id=? AND host=?`,
		id, address)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return pin, err
}

// hostKeyCallback trusts the first key received for this server. Later
// connections must present the same key before SSH sends the password.
func (h *ConsoleHandler) hostKeyCallback(ctx context.Context, serverID string) ssh.HostKeyCallback {
	return func(host string, _ net.Addr, key ssh.PublicKey) error {
		fingerprint := ssh.FingerprintSHA256(key)
		if _, err := h.db.ExecContext(ctx, `INSERT INTO console_host_keys (server_id, host, fingerprint, key_type)
			VALUES (?, ?, ?, ?) ON CONFLICT(server_id, host) DO NOTHING`, serverID, host, fingerprint, key.Type()); err != nil {
			return err
		}
		pin, err := h.loadHostKey(ctx, serverID, host)
		if err != nil {
			return err
		}
		if pin.Fingerprint != fingerprint {
			return fmt.Errorf("SSH host key changed for %s", host)
		}
		return nil
	}
}

func hostKeyAlgorithms(keyType string) []string {
	switch keyType {
	case "":
		return nil // First contact uses the SSH client's defaults.
	case ssh.KeyAlgoRSA:
		return []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSA}
	case ssh.CertAlgoRSAv01:
		return []string{ssh.CertAlgoRSASHA256v01, ssh.CertAlgoRSASHA512v01, ssh.CertAlgoRSAv01}
	default:
		return []string{keyType}
	}
}

var errHostKeyProbed = errors.New("host key collected without authenticating")

// probeConsoleHostKey prefers the pinned key type, then allows a different key
// type to be displayed if iDRAC no longer offers the previous one. It aborts
// the SSH exchange before authentication and never uses iDRAC credentials.
func probeConsoleHostKey(ctx context.Context, address, keyType string) (consoleHostKey, error) {
	preferred := hostKeyAlgorithms(keyType)
	fallback := append(ssh.SupportedAlgorithms().HostKeys, ssh.KeyAlgoRSA, ssh.CertAlgoRSAv01)
	algorithms := append(preferred, slices.DeleteFunc(fallback, func(algo string) bool {
		return slices.Contains(preferred, algo)
	})...)
	var presented consoleHostKey
	conn, err := dialConsole(ctx, address, &ssh.ClientConfig{
		HostKeyAlgorithms: algorithms,
		Timeout:           15 * time.Second,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			presented = consoleHostKey{Fingerprint: ssh.FingerprintSHA256(key), KeyType: key.Type()}
			return errHostKeyProbed
		},
	})
	if conn != nil {
		_ = conn.Close()
	}
	if errors.Is(err, errHostKeyProbed) {
		return presented, nil
	}
	return consoleHostKey{}, err
}

func (h *ConsoleHandler) InspectHostKey(c *gin.Context) {
	id := c.Param("id")
	address, pin, ok := h.pinnedConsoleHost(c, id)
	if !ok {
		return
	}
	newKey, err := probeConsoleHostKey(c.Request.Context(), address, pin.KeyType)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "could not inspect the current iDRAC SSH host key"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, hostKeyChange{OldFingerprint: pin.Fingerprint, NewFingerprint: newKey.Fingerprint})
}

func (h *ConsoleHandler) ForgetHostKey(c *gin.Context) {
	var change hostKeyChange
	if err := c.ShouldBindJSON(&change); err != nil || change.OldFingerprint == change.NewFingerprint {
		c.JSON(http.StatusBadRequest, gin.H{"error": "confirm the old and new SSH host key fingerprints"})
		return
	}
	id := c.Param("id")
	address, pin, ok := h.pinnedConsoleHost(c, id)
	if !ok {
		return
	}
	if pin.Fingerprint != change.OldFingerprint {
		c.JSON(http.StatusConflict, gin.H{"error": "saved SSH host key changed; check the fingerprints again"})
		return
	}
	ctx := c.Request.Context()
	presented, err := probeConsoleHostKey(ctx, address, pin.KeyType)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "could not inspect the current iDRAC SSH host key"})
		return
	}
	if presented.Fingerprint != change.NewFingerprint {
		c.JSON(http.StatusConflict, gin.H{"error": "presented SSH host key changed; check the fingerprints again"})
		return
	}
	// Replace the obsolete pin atomically with the key the operator verified.
	// An unrelated key must never become trusted during a first-contact gap.
	res, err := h.db.ExecContext(ctx, `UPDATE console_host_keys SET fingerprint=?, key_type=?
		WHERE server_id=? AND host=? AND fingerprint=?`,
		presented.Fingerprint, presented.KeyType, id, address, pin.Fingerprint)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not save the verified SSH host key"})
		return
	}
	if count, _ := res.RowsAffected(); count != 1 {
		c.JSON(http.StatusConflict, gin.H{"error": "saved SSH host key changed; check the fingerprints again"})
		return
	}
	c.Status(http.StatusNoContent)
}

func (h *ConsoleHandler) pinnedConsoleHost(c *gin.Context, id string) (string, consoleHostKey, bool) {
	ctx := c.Request.Context()
	var hostname string
	if err := h.db.GetContext(ctx, &hostname, "SELECT hostname FROM servers WHERE id=?", id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "server not found"})
		} else {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load server hostname"})
		}
		return "", consoleHostKey{}, false
	}
	address := net.JoinHostPort(hostname, h.sshPort)
	pin, err := h.loadHostKey(ctx, id, address)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load SSH host key"})
		return "", consoleHostKey{}, false
	}
	if pin.Fingerprint == "" {
		c.JSON(http.StatusNotFound, gin.H{"error": "no saved SSH host key for this server"})
		return "", consoleHostKey{}, false
	}
	return address, pin, true
}
