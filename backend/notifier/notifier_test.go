package notifier

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dell-infra-manager/backend/database"
	"github.com/dell-infra-manager/backend/models"
)

func smtpFixture(t *testing.T) (net.Listener, string, int) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	host, portText, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	return listener, host, port
}

func TestPasswordlessRelayDeliversProductionAlert(t *testing.T) {
	listener, host, port := smtpFixture(t)
	db, err := database.Open(filepath.Join(t.TempDir(), "notifier.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	n := New(db)
	err = n.SaveSettings(&models.NotificationSettings{
		Enabled: true, SMTPHost: host, SMTPPort: port, SMTPFrom: "fixture@example.test",
		Recipients: `["recipient@example.test"]`, OnServerOffline: true,
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			result <- err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		peer := textproto.NewConn(conn)
		_ = peer.PrintfLine("220 localhost fixture")
		for {
			line, err := peer.ReadLine()
			if err != nil {
				result <- err
				return
			}
			command, _, _ := strings.Cut(line, " ")
			switch command {
			case "EHLO", "HELO", "MAIL", "RCPT":
				_ = peer.PrintfLine("250 OK")
			case "DATA":
				_ = peer.PrintfLine("354 send message")
				if _, err := io.Copy(io.Discard, peer.DotReader()); err != nil {
					result <- err
					return
				}
				_ = peer.PrintfLine("250 queued")
			case "QUIT":
				_ = peer.PrintfLine("221 bye")
				result <- nil
				return
			default:
				result <- fmt.Errorf("unexpected SMTP command")
				return
			}
		}
	}()
	ctx, cancel := context.WithCancel(t.Context())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		n.Run(ctx)
	}()
	defer func() {
		cancel()
		<-runDone
	}()
	n.SendAsync("server_offline", "fixture", "Fixture alert", "Test message")
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("passwordless alert was not delivered")
	}
}

func TestSilentSMTPServerDoesNotHoldSenderPastDeadline(t *testing.T) {
	listener, host, port := smtpFixture(t)
	disconnected := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			disconnected <- err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
		_, err = bufio.NewReader(conn).ReadByte() // no greeting
		disconnected <- err
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	n := &Notifier{}
	start := time.Now()
	err := n.smtpSendInner(ctx, &models.NotificationSettings{
		SMTPHost: host, SMTPPort: port, SMTPFrom: "fixture@example.test",
	}, []string{"recipient@example.test"}, "Fixture alert", "Test message")
	if err == nil || time.Since(start) > 2*time.Second {
		t.Fatal("silent SMTP relay did not time out promptly")
	}
	select {
	case err := <-disconnected:
		if err != io.EOF {
			t.Fatalf("connection did not close at deadline: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("connection remained open")
	}
}
