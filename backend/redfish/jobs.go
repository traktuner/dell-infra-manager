package redfish

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
)

type IDRACJob struct {
	ID              string `json:"Id"`
	Name            string `json:"Name"`
	JobType         string `json:"JobType"`
	JobState        string `json:"JobState"`
	PercentComplete int    `json:"PercentComplete"`
	Message         string `json:"Message"`
	StartTime       string `json:"StartTime"`
	EndTime         string `json:"EndTime"`
}

// jobsCollection holds the inline-expanded Members from $expand=*.
type jobsCollection struct {
	Members  []IDRACJob `json:"Members"`
	Count    *int       `json:"Members@odata.count"`
	NextLink string     `json:"Members@odata.nextLink"`
}

// GetJobs may follow continuations for display only.
func (c *Client) GetJobs() ([]IDRACJob, error) {
	jobs, err := c.readJobQueue(false)
	if err != nil {
		return nil, err
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].StartTime > jobs[j].StartTime })
	return jobs, nil
}

// GetCompleteJobQueue requires a single counted snapshot for mutations.
// Page offsets can shift while the total count stays unchanged.
func (c *Client) GetCompleteJobQueue() ([]IDRACJob, error) {
	return c.readJobQueue(true)
}

func (c *Client) readJobQueue(requireSnapshot bool) ([]IDRACJob, error) {
	const collection = "/Managers/iDRAC.Embedded.1/Jobs"
	base, err := url.Parse(c.baseURL + collection)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(c.requestContext(), requestTimeout)
	defer cancel()
	client := c.WithContext(ctx).withoutJobRedirects()

	jobs := []IDRACJob{}
	ids := make(map[string]bool)
	seen := make(map[string]bool)
	var count *int
	page := collection + "?$expand=*($levels=1)"
	for {
		if seen[page] || len(seen) >= 256 {
			return nil, errors.New("invalid or excessive iDRAC job pagination")
		}
		seen[page] = true
		var col jobsCollection
		if err := client.get(page, &col); err != nil {
			return nil, err
		}
		if requireSnapshot && (col.Count == nil || col.NextLink != "") {
			return nil, errors.New("cannot verify the iDRAC job queue in a single counted response")
		}
		if col.Members == nil {
			return nil, errors.New("missing iDRAC job list")
		}
		if col.Count != nil {
			if count != nil && *count != *col.Count {
				return nil, errors.New("iDRAC job count changed during pagination")
			}
			count = col.Count
		}
		for _, job := range col.Members {
			if job.ID == "" || strings.TrimSpace(job.ID) != job.ID || ids[job.ID] {
				return nil, errors.New("missing or duplicate iDRAC job ID")
			}
			ids[job.ID] = true
			jobs = append(jobs, job)
		}
		if col.NextLink == "" {
			break
		}
		next, err := base.Parse(col.NextLink)
		if err != nil || next.Scheme != base.Scheme || next.Host != base.Host || next.User != nil || next.Fragment != "" ||
			strings.TrimSuffix(next.Path, "/") != base.Path || next.RawQuery == "" {
			return nil, errors.New("unexpected iDRAC job continuation")
		}
		page = collection + "?" + next.RawQuery
	}
	if count != nil && *count != len(jobs) {
		return nil, errors.New("iDRAC returned an incomplete job queue")
	}
	return jobs, nil
}

var (
	ErrJobGone              = errors.New("iDRAC no longer lists this job")
	ErrJobDeleteUnreachable = errors.New("could not reach iDRAC to delete the job")
)

const jobPath = "/Managers/iDRAC.Embedded.1/Jobs/"

var singleJobID = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9_.-]*$`)

func ValidJobID(id string) bool {
	return singleJobID.MatchString(id) && !strings.HasPrefix(strings.ToUpper(id), "JID_CLEARALL")
}

// A new Location must identify one job or task on this controller. Return
// the canonical path so polling and the pre-upload snapshot use the same ID.
func (c *Client) jobLocation(location string) (string, error) {
	u, err := url.Parse(location)
	if err != nil || u.User != nil || u.RawPath != "" || strings.ContainsAny(location, "?#%") {
		return "", errors.New("invalid iDRAC job location")
	}
	if u.IsAbs() || u.Host != "" {
		base, err := url.Parse(c.baseURL)
		if err != nil || u.Scheme != base.Scheme || !strings.EqualFold(strings.TrimSuffix(u.Host, ":443"), strings.TrimSuffix(base.Host, ":443")) {
			return "", errors.New("different iDRAC job origin")
		}
	}
	for _, prefix := range []string{"/redfish/v1" + jobPath, "/redfish/v1/TaskService/Tasks/"} {
		if id, ok := strings.CutPrefix(u.Path, prefix); ok && ValidJobID(id) {
			return u.Path, nil
		}
	}
	return "", errors.New("unexpected iDRAC job path")
}

func (c *Client) jobPathFromLocation(location string) (string, error) {
	// Legacy local rows and single-job deletion use a bare ID.
	if ValidJobID(location) {
		return jobPath + location, nil
	}
	resource, err := c.jobLocation(location)
	if err != nil {
		return "", err
	}
	return jobPath + path.Base(resource), nil
}

// Job reads and deletes must stay on the selected resource.
func (c *Client) withoutJobRedirects() *Client {
	client := *c
	httpClient := *c.httpClient
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client.httpClient = &httpClient
	return &client
}

func (c *Client) GetJob(location string) (*IDRACJob, error) {
	path, err := c.jobPathFromLocation(location)
	if err != nil {
		return nil, err
	}
	var j IDRACJob
	if err := c.withoutJobRedirects().get(path, &j); err != nil {
		var status *statusError
		if errors.As(err, &status) && status.code == http.StatusNotFound {
			return nil, ErrJobGone
		}
		return nil, err
	}
	if !ValidJobID(j.ID) || path != jobPath+j.ID {
		return nil, errors.New("iDRAC returned a different or missing job ID")
	}
	return &j, nil
}

// ConfirmJobAbsent requires more than a 404 from an individual job URL.
func (c *Client) ConfirmJobAbsent(location string) error {
	path, err := c.jobPathFromLocation(location)
	if err != nil {
		return err
	}
	jobs, err := c.GetCompleteJobQueue()
	if err != nil {
		return fmt.Errorf("cannot confirm job removal: %w", err)
	}
	for _, job := range jobs {
		if path == jobPath+url.PathEscape(job.ID) {
			return errors.New("iDRAC still lists this job")
		}
	}
	return nil
}

func (c *Client) DeleteJob(location string, terminal bool) error {
	resource, err := c.jobPathFromLocation(location)
	if err != nil {
		return err
	}
	resp, err := c.deleteJobQueue(path.Base(resource))
	if err != nil {
		var network *net.OpError
		var timeout net.Error
		if errors.As(err, &network) || (errors.As(err, &timeout) && timeout.Timeout()) ||
			errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return fmt.Errorf("%w: %w", ErrJobDeleteUnreachable, err)
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		if terminal {
			return nil
		}
		return c.ConfirmJobAbsent(location)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("delete job was not confirmed (%d): %s", resp.StatusCode, string(b))
	}
	return nil
}

// Dell uses the same action for a validated single ID and the queue-wide command.
func (c *Client) deleteJobQueue(id string) (*http.Response, error) {
	body, _ := json.Marshal(map[string]string{"JobID": id})
	return c.withoutJobRedirects().post(
		"/Managers/iDRAC.Embedded.1/Oem/Dell/DellJobService/Actions/DellJobService.DeleteJobQueue",
		bytes.NewReader(body), "application/json",
	)
}

func (c *Client) ClearJobQueue() error {
	resp, err := c.deleteJobQueue("JID_CLEARALL")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("clear job queue was not confirmed (%d): %s", resp.StatusCode, string(b))
	}
	return nil
}

// IsJobDone returns true for terminal states.
func IsJobDone(state string) bool {
	switch state {
	case "Completed", "CompletedWithErrors", "Failed", "RebootFailed",
		"Canceled", "Cancelled", "Killed", "Exception", "Invalid", "Removed":
		return true
	default:
		return false
	}
}
