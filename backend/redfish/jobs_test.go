package redfish

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDisplayedQueuePagination(t *testing.T) {
	for _, tc := range []struct {
		name, link, last string
		complete         bool
	}{
		{"relative", "?page=2", `{"Members":[{"Id":"second"}]}`, true},
		{"absolute", "/redfish/v1/Managers/iDRAC.Embedded.1/Jobs?page=2", `{"Members":[{"Id":"second"}],"Members@odata.count":2}`, true},
		{"duplicate", "?page=2", `{"Members":[{"Id":"first"}]}`, false},
		{"cycle", "?page=2", `{"Members":[{"Id":"second"}],"Members@odata.nextLink":"?page=2"}`, false},
		{"unexpanded", "?page=2", `{"Members":[{"@odata.id":"JID_2"}]}`, false},
		{"inconsistent", "?page=2", `{"Members":[{"Id":"second"}],"Members@odata.count":1}`, false},
		{"foreign", "https://example.invalid/redfish/v1/Managers/iDRAC.Embedded.1/Jobs?page=2", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") == "2" {
					fmt.Fprint(w, tc.last)
					return
				}
				fmt.Fprintf(w, `{"Members":[{"Id":"first"}],"Members@odata.count":2,"Members@odata.nextLink":%q}`, tc.link)
			}))
			defer srv.Close()
			client := loopbackClient(t, srv, false)
			jobs, err := client.GetJobs()
			if (err == nil) != tc.complete || tc.complete && (len(jobs) != 2 || jobs[1].ID != "second") {
				t.Fatalf("jobs=%v err=%v", jobs, err)
			}
		})
	}
}

func TestMutationRequiresSingleCompleteQueueResponse(t *testing.T) {
	for _, tc := range []struct {
		name  string
		code  int
		first string
	}{
		{"partial", 206, `{"Members":[],"Members@odata.count":0}`},
		{"missing count", 200, `{"Members":[]}`},
		{"same count changed members", 200, `{"Members":[{"Id":"first"}],"Members@odata.count":2,"Members@odata.nextLink":"?page=2"}`},
		{"trailing data", 200, `{"Members":[],"Members@odata.count":0}{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					w.WriteHeader(404)
					return
				}
				if r.URL.Query().Get("page") == "2" {
					// Queue changed from [first, target] to [target, last].
					fmt.Fprint(w, `{"Members":[{"Id":"last"}],"Members@odata.count":2}`)
					return
				}
				w.WriteHeader(tc.code)
				fmt.Fprint(w, tc.first)
			}))
			defer srv.Close()
			client := loopbackClient(t, srv, false)
			if jobs, err := client.GetCompleteJobQueue(); err == nil {
				t.Errorf("unsafe upload snapshot %v", jobs)
			}
			if err := client.DeleteJob("target", false); err == nil {
				t.Error("unsafe confirmation of active job deletion")
			}
		})
	}
}
