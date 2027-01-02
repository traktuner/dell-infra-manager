// Package notifier sends SMTP email alerts for important events.
// Settings live in the notification_settings DB row (single-row table).
//
// Event types currently supported:
//   - "server_offline"     → server became unreachable
//   - "health_critical"    → hardware health flipped to Critical
//   - "job_failed"         → an iDRAC job ended with state Failed
//   - "firmware_uncertain" → upload could not be confirmed
//   - "firmware_updates"   → new firmware versions available (digest, daily)
//
// Delivered offline and critical alerts remain suppressed until recovery.
package notifier

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"github.com/dell-infra-manager/backend/crypto"
	"github.com/dell-infra-manager/backend/models"
	"github.com/jmoiron/sqlx"
)

// DedupCooldown caps how often we send the same event-for-the-same-server.
// 1 hour is a reasonable balance between "actionable" and "not spammy" for
// homelab/small fleet use. Override per deployment if needed.
const DedupCooldown = 1 * time.Hour

const smtpTimeout = 15 * time.Second

type notification struct {
	event, serverID, subject, body string
	resetID                        string
}

type Notifier struct {
	db      *sqlx.DB
	pending chan notification
}

func New(db *sqlx.DB) *Notifier {
	return &Notifier{db: db, pending: make(chan notification, 64)}
}

func (n *Notifier) Run(ctx context.Context) {
	// Retry only resets already reached in FIFO order. Reading all stored
	// resets here could apply a later recovery ahead of an earlier alert.
	type key struct{ server, event string }
	failed := make(map[key]notification)
	// Keys whose alert was already delivered while the reset is still failing.
	delivered := make(map[key]bool)
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-n.pending:
			if ctx.Err() != nil {
				return
			}
			k := key{msg.serverID, msg.event}
			if msg.resetID != "" {
				failed[k] = msg
				delete(delivered, k) // a recovery starts a new incident
			}
			if reset, ok := failed[k]; ok {
				if err := n.clearDedup(ctx, reset); err != nil {
					log.Printf("notifier: clear %s cooldown before next alert: %v", msg.event, err)
				} else {
					delete(failed, k)
					if delivered[k] {
						// The reset also removed the mark of the mail that was just sent.
						n.markSent(k.server, k.event)
						delete(delivered, k)
					}
				}
			}
			if msg.resetID != "" {
				continue
			}
			// A failed reset leaves the previous incident's suppression in
			// place. Send the new incident's alert once despite it.
			if _, resetPending := failed[k]; !resetPending {
				n.send(ctx, msg.event, msg.serverID, msg.subject, msg.body, false)
			} else if !delivered[k] {
				delivered[k] = n.send(ctx, msg.event, msg.serverID, msg.subject, msg.body, true)
			}
		}
	}
}

// SendAsync keeps SMTP delays out of the polling loop.
func (n *Notifier) SendAsync(event, serverID, subject, body string) {
	select {
	case n.pending <- notification{event: event, serverID: serverID, subject: subject, body: body}:
	default:
		log.Printf("notifier: queue full, dropped %s alert", event)
	}
}

// ClearDedup clears a server event's cooldown in the same order as queued
// emails, so an earlier in-flight send cannot restore the cleared cooldown.
func (n *Notifier) ClearDedup(ctx context.Context, event, serverID, resetID string) {
	select {
	case n.pending <- notification{event: event, serverID: serverID, resetID: resetID}:
	case <-ctx.Done():
	}
}

func (n *Notifier) clearDedup(ctx context.Context, msg notification) error {
	tx, err := n.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM notification_dedup WHERE server_id=? AND event=?`, msg.serverID, msg.event); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM notification_resets WHERE server_id=? AND event=? AND reset_id=?`,
		msg.serverID, msg.event, msg.resetID); err != nil {
		return err
	}
	return tx.Commit()
}

// LoadSettings returns the current SMTP configuration. Always non-nil thanks
// to the seed row inserted by the migration.
func (n *Notifier) LoadSettings() (*models.NotificationSettings, error) {
	var s models.NotificationSettings
	if err := n.db.Get(&s, `SELECT * FROM notification_settings WHERE id = 1`); err != nil {
		return nil, err
	}
	s.HasPassword = s.SMTPPassword != ""
	return &s, nil
}

// SaveSettings persists the user-edited config. The plaintext password (if
// any) is encrypted with the same key as iDRAC credentials. Pass empty
// password to keep the existing one.
func (n *Notifier) SaveSettings(in *models.NotificationSettings, plainPassword string) error {
	encPassword := ""
	switch {
	case plainPassword != "":
		var err error
		encPassword, err = crypto.Encrypt(plainPassword)
		if err != nil {
			return fmt.Errorf("encrypt smtp password: %w", err)
		}
	default:
		// Keep existing — read it back from DB.
		var existing string
		n.db.Get(&existing, `SELECT smtp_password FROM notification_settings WHERE id = 1`)
		encPassword = existing
	}

	_, err := n.db.Exec(`
		UPDATE notification_settings SET
			enabled = ?,
			smtp_host = ?, smtp_port = ?, smtp_username = ?, smtp_password = ?,
			smtp_from = ?, smtp_tls = ?, recipients = ?,
			on_server_offline = ?, on_health_critical = ?, on_job_failed = ?, on_firmware_updates = ?,
			updated_at = CURRENT_TIMESTAMP
		WHERE id = 1`,
		in.Enabled, in.SMTPHost, in.SMTPPort, in.SMTPUsername, encPassword,
		in.SMTPFrom, in.SMTPTLS, in.Recipients,
		in.OnServerOffline, in.OnHealthCritical, in.OnJobFailed, in.OnFirmwareUpdates,
	)
	return err
}

// Send fires off a single email if the event isn't deduped and the relevant
// per-event toggle is on. serverID can be empty for non-server-scoped events
// ("firmware_updates" digest); dedup key falls back to "_global".
func (n *Notifier) Send(event, serverID, subject, body string) {
	n.send(context.Background(), event, serverID, subject, body, false)
}

// send reports whether the mail was handed to the relay.
func (n *Notifier) send(ctx context.Context, event, serverID, subject, body string, skipDedup bool) bool {
	settings, err := n.LoadSettings()
	if err != nil || !settings.Enabled || settings.SMTPHost == "" {
		return false
	}
	if !n.eventEnabled(settings, event) {
		return false
	}
	dedupKey := serverID
	if dedupKey == "" {
		dedupKey = "_global"
	}
	if !skipDedup && n.recentlySent(dedupKey, event) {
		return false
	}

	recipients, err := parseRecipients(settings.Recipients)
	if err != nil || len(recipients) == 0 {
		log.Printf("notifier: no recipients configured (recipients=%q)", settings.Recipients)
		return false
	}

	if err := n.smtpSend(ctx, settings, recipients, subject, body); err != nil {
		log.Printf("notifier: SMTP send failed: %v", err)
		return false
	}
	n.markSent(dedupKey, event)
	log.Printf("notifier: %s [%s] sent to %d recipient(s)", event, dedupKey, len(recipients))
	return true
}

// TestSend ignores the enable flag and dedup — used by the "Send Test Email"
// button in Settings. Returns the SMTP error to the caller for display.
func (n *Notifier) TestSend(settings *models.NotificationSettings, plainPassword string) error {
	// If user provided a fresh password, use it; else decrypt the stored one.
	pw := plainPassword
	if pw == "" && settings.SMTPPassword != "" {
		var err error
		pw, err = crypto.Decrypt(settings.SMTPPassword)
		if err != nil {
			return fmt.Errorf("decrypt stored password: %w", err)
		}
	}
	recipients, err := parseRecipients(settings.Recipients)
	if err != nil || len(recipients) == 0 {
		return fmt.Errorf("no recipients configured")
	}
	cfg := *settings
	cfg.SMTPPassword = pw // pass plaintext to smtpSendInner via local copy
	return n.smtpSendInner(context.Background(), &cfg, recipients,
		"[Dell iDRAC Manager] Test email",
		"This is a test email from the Dell iDRAC Manager.\n\nIf you can read this, SMTP is configured correctly.")
}

// ── helpers ─────────────────────────────────────────────────────────────────

func (n *Notifier) eventEnabled(s *models.NotificationSettings, event string) bool {
	switch event {
	case "server_offline":
		return s.OnServerOffline
	case "health_critical":
		return s.OnHealthCritical
	case "job_failed", "firmware_uncertain":
		return s.OnJobFailed
	case "firmware_updates":
		return s.OnFirmwareUpdates
	}
	return false
}

func (n *Notifier) recentlySent(serverID, event string) bool {
	var sentAt time.Time
	err := n.db.Get(&sentAt,
		`SELECT sent_at FROM notification_dedup WHERE server_id=? AND event=?`,
		serverID, event)
	if err != nil {
		return false
	}
	return event == "server_offline" || event == "health_critical" || time.Since(sentAt) < DedupCooldown
}

func (n *Notifier) markSent(serverID, event string) {
	n.db.Exec(`
		INSERT INTO notification_dedup (server_id, event, sent_at) VALUES (?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(server_id, event) DO UPDATE SET sent_at = CURRENT_TIMESTAMP`,
		serverID, event)
}

func parseRecipients(raw string) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	var list []string
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(list))
	for _, r := range list {
		r = strings.TrimSpace(r)
		if r != "" {
			out = append(out, r)
		}
	}
	return out, nil
}

func (n *Notifier) smtpSend(ctx context.Context, s *models.NotificationSettings, to []string, subject, body string) error {
	cfg := *s
	if s.SMTPPassword != "" {
		pw, err := crypto.Decrypt(s.SMTPPassword)
		if err != nil {
			return fmt.Errorf("decrypt smtp password: %w", err)
		}
		cfg.SMTPPassword = pw
	}
	return n.smtpSendInner(ctx, &cfg, to, subject, body)
}

// smtpSendInner expects SMTPPassword in plaintext.
func (n *Notifier) smtpSendInner(ctx context.Context, s *models.NotificationSettings, to []string, subject, body string) error {
	addr := net.JoinHostPort(s.SMTPHost, strconv.Itoa(s.SMTPPort))
	from := s.SMTPFrom
	if from == "" {
		from = s.SMTPUsername
	}
	var auth smtp.Auth
	if s.SMTPUsername != "" {
		auth = smtp.PlainAuth("", s.SMTPUsername, s.SMTPPassword, s.SMTPHost)
	}
	msg := []byte(fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s",
		from, strings.Join(to, ", "), subject, body))

	ctx, cancel := context.WithTimeout(ctx, smtpTimeout)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}

	tlsConfig := &tls.Config{ServerName: s.SMTPHost}
	var smtpConn net.Conn = conn
	if s.SMTPTLS == "tls" {
		tlsConn := tls.Client(conn, tlsConfig)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return err
		}
		smtpConn = tlsConn
	}
	c, err := smtp.NewClient(smtpConn, s.SMTPHost)
	if err != nil {
		return err
	}
	defer c.Close()
	if s.SMTPTLS != "tls" {
		// Preserve the opportunistic STARTTLS used by smtp.SendMail.
		if ok, _ := c.Extension("STARTTLS"); ok {
			if err := c.StartTLS(tlsConfig); err != nil {
				return err
			}
		}
	}
	if auth != nil {
		if err := c.Auth(auth); err != nil {
			return err
		}
	}
	if err := c.Mail(from); err != nil {
		return err
	}
	for _, addr := range to {
		if err := c.Rcpt(addr); err != nil {
			return err
		}
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	// DATA's final 250 transfers responsibility to the relay. A missing
	// QUIT reply cannot undo acceptance and must not cause another send.
	_ = c.Quit()
	return nil
}
