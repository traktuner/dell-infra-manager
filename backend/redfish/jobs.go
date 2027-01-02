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

// GetJobs fetches all iDRAC jobs in a single Redfish call using $expand=*,
// which inlines each Job's full payload into the collection response.
// This avoids the N+1 fan-out we'd otherwise need to dereference Members refs.
func (c *Client) GetJobs() ([]IDRACJob, error) {
	col, err := c.getJobsCollection()
	if err != nil {
		return nil, err
	}
	// Most-recently-started first. iDRAC sometimes uses "TIME_NA" as a placeholder
	// for not-yet-started jobs — those sort last naturally with string compare.
	sort.Slice(col.Members, func(i, j int) bool {
		return col.Members[i].StartTime > col.Members[j].StartTime
	})
	if col.Members == nil {
		col.Members = []IDRACJob{}
	}
	return col.Members, nil
}

// GetCompleteJobQueue provides a snapshot for comparing job IDs across a
// firmware upload. Partial or unexpanded collections cannot prove a job is new.
func (c *Client) GetCompleteJobQueue() ([]IDRACJob, error) {
	col, err := c.getJobsCollection()
	if err != nil {
		return nil, err
	}
	if col.Members == nil || col.NextLink != "" || (col.Count != nil && *col.Count != len(col.Members)) {
		return nil, errors.New("iDRAC returned an incomplete job queue")
	}
	for _, job := range col.Members {
		if job.ID == "" {
			return nil, errors.New("iDRAC did not return expanded jobs")
		}
	}
	return col.Members, nil
}

func (c *Client) getJobsCollection() (jobsCollection, error) {
	var col jobsCollection
	err := c.get("/Managers/iDRAC.Embedded.1/Jobs?$expand=*($levels=1)", &col)
	return col, err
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

func (c *Client) DeleteJob(location string) error {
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
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotFound {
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
