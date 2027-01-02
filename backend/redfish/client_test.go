package redfish

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func loopbackClient(t *testing.T, srv *httptest.Server, verify bool) *Client {
	t.Helper()
	host, portText, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	return NewClient(host, port, "fixture", "fixture", verify)
}

func TestRedfishReusesConnectionsWithoutSharingTLSVerificationPolicy(t *testing.T) {
	var connections atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "{}")
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	srv.StartTLS()
	defer srv.Close()
	for range 20 {
		if err := loopbackClient(t, srv, false).Ping(); err != nil {
			t.Fatal(err)
		}
	}
	if got := connections.Load(); got != 1 {
		t.Fatalf("20 calls used %d TCP connections, want 1", got)
	}
	if err := loopbackClient(t, srv, true).Ping(); err == nil {
		t.Fatal("verified client accepted the fixture's untrusted certificate")
	}
}

func TestRedfishCancellationReachesRequest(t *testing.T) {
	started := make(chan struct{})
	unblock := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	defer srv.Close()
	defer close(unblock)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := loopbackClient(t, srv, false).WithContext(ctx)
	done := make(chan error, 1)
	go func() { done <- client.Ping() }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected canceled, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("canceling the worker did not cancel its request")
	}
}

func TestFailedInventoryMembersRemainVisible(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redfish/v1/UpdateService/FirmwareInventory":
			_, _ = io.WriteString(w, `{"Members":[{"@odata.id":"/redfish/v1/Firmware/Installed-fixture"},{"@odata.id":"/redfish/v1/Firmware/Previous-fixture"}]}`)
		case "/redfish/v1/Systems/System.Embedded.1/Storage":
			_, _ = io.WriteString(w, `{"Members":[{"@odata.id":"/redfish/v1/Storage/C0"},{"@odata.id":"/redfish/v1/Storage/C1"}]}`)
		case "/redfish/v1/Storage/C0":
			_, _ = io.WriteString(w, `{"Id":"C0","Drives":[{"@odata.id":"/redfish/v1/Drives/D0"},{"@odata.id":"/redfish/v1/Drives/D1"}]}`)
		case "/redfish/v1/Drives/D0":
			_, _ = io.WriteString(w, `{"Id":"D0","Status":{"Health":"OK"}}`)
		default:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	client := loopbackClient(t, srv, false)
	inventory, err := client.GetFirmwareInventory()
	if err != nil || len(inventory) != 1 || inventory[0].ID != "Installed-fixture" || inventory[0].Status.Health != "Unreadable" {
		t.Fatalf("expected an unreadable installed component and no history: %#v, %v", inventory, err)
	}
	details, err := client.GetStorage()
	if err != nil || len(details) != 2 || len(details[0].Drives) != 2 || details[0].Drives[0].Status.Health != "OK" ||
		details[0].Drives[1].ID != "D1" || details[0].Drives[1].Status.Health != "Unreadable" || details[1].Controller.Status.Health != "Unreadable" {
		t.Fatalf("partial storage failure was not visible: %#v, %v", details, err)
	}
}
