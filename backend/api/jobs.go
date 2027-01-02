package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/dell-infra-manager/backend/database"
	"github.com/dell-infra-manager/backend/models"
	"github.com/dell-infra-manager/backend/redfish"
	"github.com/gin-gonic/gin"
	"github.com/jmoiron/sqlx"
)

type JobsHandler struct {
	db  *sqlx.DB
	hub *Hub
}

func NewJobsHandler(db *sqlx.DB, hub *Hub) *JobsHandler {
	return &JobsHandler{db: db, hub: hub}
}

func (h *JobsHandler) GetServerJobs(c *gin.Context) {
	jobs := []models.Job{}
	h.db.Select(&jobs, `SELECT * FROM jobs WHERE server_id = ? ORDER BY created_at DESC`, c.Param("id"))
	c.JSON(http.StatusOK, jobs)
}

func (h *JobsHandler) GetAllJobs(c *gin.Context) {
	jobs := []models.Job{}
	h.db.Select(&jobs, `SELECT * FROM jobs ORDER BY created_at DESC`)
	c.JSON(http.StatusOK, jobs)
}

// GetIDRACJobs returns the live iDRAC job queue (not our local DB) — Lifecycle
// Controller jobs, config jobs, etc. — fetched in a single Redfish call via $expand.
func (h *JobsHandler) GetIDRACJobs(c *gin.Context) {
	client, err := buildClient(h.db, c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "server not found"})
		return
	}
	jobs, err := client.GetJobs()
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, jobs)
}

// DeleteJob confirms removal with iDRAC when possible. Terminal jobs can also be removed locally when iDRAC is unreachable.
func (h *JobsHandler) DeleteJob(c *gin.Context) {
	id, jid := c.Param("id"), c.Param("jid")
	release, ok := lockJobQueue(c, id)
	if !ok {
		return
	}
	defer release()

	var job models.Job
	if err := h.db.Get(&job, `SELECT * FROM jobs WHERE id=? AND server_id=?`, jid, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "job not found"})
		} else {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load job"})
		}
		return
	}
	ctx, cancel := jobMutationContext(c.Request.Context())
	defer cancel()

	if job.IDRACJobID != nil && *job.IDRACJobID != "" {
		client, err := buildClient(h.db, id)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		terminal := job.Status == models.JobStatusDone || job.Status == models.JobStatusFailed
		if err := client.WithContext(ctx).DeleteJob(*job.IDRACJobID); err != nil &&
			!(terminal && errors.Is(err, redfish.ErrJobDeleteUnreachable)) {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
	} else if job.Status == models.JobStatusRunning && job.Type == models.JobTypeFirmwareUpdate {
		c.JSON(http.StatusConflict, gin.H{"error": "this firmware job has no confirmed iDRAC reference; inspect the iDRAC queue"})
		return
	}

	if _, err := h.db.ExecContext(ctx, `DELETE FROM jobs WHERE id=? AND server_id=?`, jid, id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not delete local job"})
		return
	}
	c.Status(http.StatusNoContent)
}

// ClearAllJobs clears the iDRAC queue before removing active local jobs that
// existed when the clear started. Firmware queued during the request stays queued.
func (h *JobsHandler) ClearAllJobs(c *gin.Context) {
	id := c.Param("id")
	release, ok := lockJobQueue(c, id)
	if !ok {
		return
	}
	defer release()

	client, err := buildClient(h.db, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "server not found"})
		} else {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load iDRAC credentials"})
		}
		return
	}
	var jobs []string
	if err := h.db.Select(&jobs, `SELECT id FROM jobs WHERE server_id=? AND status IN ('queued','running')`, id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load local jobs"})
		return
	}
	ctx, cancel := jobMutationContext(c.Request.Context())
	defer cancel()
	if err := client.WithContext(ctx).ClearJobQueue(); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}

	if err := h.deleteClearedJobs(ctx, jobs); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not clear local jobs"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *JobsHandler) deleteClearedJobs(ctx context.Context, jobs []string) error {
	tx, err := h.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, jid := range jobs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE id=? AND status IN ('queued','running')`, jid); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func lockJobQueue(c *gin.Context, serverID string) (func(), bool) {
	release, ok := database.TryLockJobQueue(serverID)
	if !ok {
		c.JSON(http.StatusConflict, gin.H{"error": "another operation on this iDRAC job queue is in progress"})
	}
	return release, ok
}

// The remote mutation may already have taken effect when the browser disconnects.
// Keep both sides of the operation bounded independently of that connection.
func jobMutationContext(request context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(request), 40*time.Second)
}
