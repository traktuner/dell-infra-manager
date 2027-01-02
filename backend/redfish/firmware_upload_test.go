package redfish

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestUploadFirmwareStreamsCompleteMultipartWithOnReset(t *testing.T) {
	payload := []byte("firmware-package-bytes")
	client := &Client{
		baseURL: "https://idrac.example/redfish/v1",
		uploadClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/redfish/v1/UpdateService/MultipartUpload" {
				t.Fatalf("unexpected path %q", req.URL.Path)
			}
			body, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatal(err)
			}
			if req.ContentLength != int64(len(body)) {
				t.Fatalf("Content-Length=%d, body=%d", req.ContentLength, len(body))
			}
			clone := req.Clone(req.Context())
			clone.Body = io.NopCloser(bytes.NewReader(body))
			reader, err := clone.MultipartReader()
			if err != nil {
				t.Fatal(err)
			}
			paramsPart, err := reader.NextPart()
			if err != nil {
				t.Fatal(err)
			}
			var params UpdateParams
			if err := json.NewDecoder(paramsPart).Decode(&params); err != nil {
				t.Fatal(err)
			}
			if params.RedfishOperationApplyTime != "OnReset" {
				t.Fatalf("unexpected apply time %q", params.RedfishOperationApplyTime)
			}
			filePart, err := reader.NextPart()
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(filePart)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("firmware payload=%q", got)
			}
			if _, err := reader.NextPart(); err != io.EOF {
				t.Fatalf("multipart did not end cleanly: %v", err)
			}
			return &http.Response{
				StatusCode: http.StatusAccepted,
				Header:     http.Header{"Location": []string{"/redfish/v1/TaskService/Tasks/JID_1"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})},
	}

	location, err := client.UploadFirmware("update.exe", bytes.NewReader(payload), int64(len(payload)), "OnReset")
	if err != nil {
		t.Fatal(err)
	}
	if location != "/redfish/v1/TaskService/Tasks/JID_1" {
		t.Fatalf("unexpected location %q", location)
	}
}

func TestUploadFirmwareRejectsImmediateApply(t *testing.T) {
	client := &Client{uploadClient: &http.Client{}}
	if _, err := client.UploadFirmware("update.exe", strings.NewReader("x"), 1, "Immediate"); err == nil {
		t.Fatal("expected Immediate apply to be rejected")
	}
}

func TestFirmwareUploadReportsUnknownAfterRequestWasSent(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close() // iDRAC may already have staged the complete upload.
	}))
	defer server.Close()
	client := &Client{baseURL: server.URL, uploadClient: server.Client()}
	_, err := client.UploadFirmware("firmware.exe", strings.NewReader("package"), 7, "OnReset")
	if !errors.Is(err, ErrFirmwareUploadUnknown) {
		t.Fatalf("upload after missing response reported %v", err)
	}
}

func TestFirmwareUploadHasSeparateResponseHeaderTimeout(t *testing.T) {
	for _, verify := range []bool{false, true} {
		client := NewClient("fixture.invalid", 443, "", "", verify)
		ordinary := client.httpClient.Transport.(*http.Transport)
		upload := client.uploadClient.Transport.(*http.Transport)
		if upload.ResponseHeaderTimeout <= ordinary.ResponseHeaderTimeout ||
			client.uploadClient.Timeout <= upload.ResponseHeaderTimeout ||
			upload.TLSClientConfig.InsecureSkipVerify != ordinary.TLSClientConfig.InsecureSkipVerify {
			t.Fatal("firmware upload needs a longer header timeout and the same TLS policy")
		}
	}
}

func TestFirmwareUploadWithoutReliableConfirmationIsUnknown(t *testing.T) {
	for _, code := range []int{502, 503, 504, 500, 408, 206, 307} {
		client := &Client{baseURL: "https://fixture.invalid", uploadClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			_, _ = io.Copy(io.Discard, r.Body)
			return &http.Response{StatusCode: code, Body: http.NoBody}, nil
		})}}
		if _, err := client.UploadFirmware("firmware.exe", strings.NewReader("pkg"), 3, "OnReset"); !errors.Is(err, ErrFirmwareUploadUnknown) {
			t.Errorf("status %d: %v", code, err)
		}
	}
}
