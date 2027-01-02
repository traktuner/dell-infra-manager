package api

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/dell-infra-manager/backend/database"
	"github.com/dell-infra-manager/backend/models"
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

// DeleteJob removes the local job only after its iDRAC job was deleted.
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
	if job.IDRACJobID != nil && *job.IDRACJobID != "" {
		client, err := buildClient(h.db, id)
		if err == nil {
			err = client.WithContext(c.Request.Context()).DeleteJob(*job.IDRACJobID)
		}
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
	}

	if _, err := h.db.Exec(`DELETE FROM jobs WHERE id=? AND server_id=?`, jid, id); err != nil {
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
	if err := client.WithContext(c.Request.Context()).ClearJobQueue(); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}

	if err := h.deleteClearedJobs(jobs); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not clear local jobs"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *JobsHandler) deleteClearedJobs(jobs []string) error {
	tx, err := h.db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, jid := range jobs {
		if _, err := tx.Exec(`DELETE FROM jobs WHERE id=? AND status IN ('queued','running')`, jid); err != nil {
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
