package redfish

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCompleteQueuePagination(t *testing.T) {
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
			jobs, err := client.GetCompleteJobQueue()
			if (err == nil) != tc.complete || tc.complete && (len(jobs) != 2 || jobs[1].ID != "second") {
				t.Fatalf("jobs=%v err=%v", jobs, err)
			}
		})
	}
}
