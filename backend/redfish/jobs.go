package redfish

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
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
	client := c.WithContext(ctx)
	httpClient := *c.httpClient
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client.httpClient = &httpClient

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

func jobPathFromLocation(location string) (string, error) {
	u, err := url.Parse(location)
	if err != nil {
		return "", fmt.Errorf("invalid iDRAC job location: %w", err)
	}
	id := path.Base(u.Path)
	if id == "." || id == "/" || id == ".." {
		return "", errors.New("missing iDRAC job ID")
	}
	return jobPath + url.PathEscape(id), nil
}

func (c *Client) GetJob(location string) (*IDRACJob, error) {
	path, err := jobPathFromLocation(location)
	if err != nil {
		return nil, err
	}
	var j IDRACJob
	if err := c.get(path, &j); err != nil {
		var status *statusError
		if errors.As(err, &status) && status.code == http.StatusNotFound {
			return nil, ErrJobGone
		}
		return nil, err
	}
	return &j, nil
}

// ConfirmJobAbsent requires more than a 404 from an individual job URL.
func (c *Client) ConfirmJobAbsent(location string) error {
	path, err := jobPathFromLocation(location)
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
	path, err := jobPathFromLocation(location)
	if err != nil {
		return err
	}
	resp, err := c.delete(path)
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

func (c *Client) ClearJobQueue() error {
	body := bytes.NewBufferString(`{"JobID":"JID_CLEARALL"}`)
	resp, err := c.post(
		"/Managers/iDRAC.Embedded.1/Oem/Dell/DellJobService/Actions/DellJobService.DeleteJobQueue",
		body, "application/json",
	)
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
