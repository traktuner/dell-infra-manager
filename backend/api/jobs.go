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

// A journal alone also exists during a live upload. Only the worker sets
// a result on an unresolved running upload, after it stops sending bytes.
const uncertainUploadSQL = `type='firmware_update' AND status='running'
	AND idrac_job_id IS NULL AND result IS NOT NULL
	AND EXISTS (SELECT 1 FROM firmware_uploads WHERE job_id=jobs.id)`

type listedJob struct {
	models.Job
	OutcomeUnknown bool `db:"outcome_unknown" json:"outcome_unknown"`
}

const listJobsSQL = `SELECT jobs.*, (` + uncertainUploadSQL + `) AS outcome_unknown FROM jobs`

func (h *JobsHandler) GetServerJobs(c *gin.Context) {
	h.listJobs(c, listJobsSQL+" WHERE server_id = ? ORDER BY created_at DESC", c.Param("id"))
}

func (h *JobsHandler) GetAllJobs(c *gin.Context) {
	h.listJobs(c, listJobsSQL+" ORDER BY created_at DESC")
}

func (h *JobsHandler) listJobs(c *gin.Context, query string, args ...any) {
	jobs := []listedJob{}
	if err := h.db.SelectContext(c.Request.Context(), &jobs, query, args...); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load jobs"})
		return
	}
	c.JSON(http.StatusOK, jobs)
}

// DismissFirmwareUpload releases only the local hold. Never fall through to
// DeleteJob: a stale browser may refer to a now-confirmed remote job.
func (h *JobsHandler) DismissFirmwareUpload(c *gin.Context) {
	var req struct {
		ConfirmLocalOnly bool `json:"confirm_local_only"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || !req.ConfirmLocalOnly {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Confirm local dismissal with confirm_local_only=true. The iDRAC queue will not be changed."})
		return
	}
	id, jid := c.Param("id"), c.Param("jid")
	release, ok := lockJobQueue(c, id)
	if !ok {
		return
	}
	defer release()
	ctx := c.Request.Context()
	tx, err := h.db.BeginTxx(ctx, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not start local dismissal"})
		return
	}
	defer tx.Rollback()
	const message = "Upload outcome unknown. Dismissed locally. The iDRAC queue was not changed."
	res, err := tx.ExecContext(ctx, `UPDATE jobs SET status='failed',finished_at=?,result=?
		WHERE id=? AND server_id=? AND `+uncertainUploadSQL, time.Now(), message, jid, id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not dismiss local upload"})
		return
	}
	if n, _ := res.RowsAffected(); n != 1 {
		c.JSON(http.StatusConflict, gin.H{"error": "Only an uncertain firmware upload can be dismissed. Refresh the job list."})
		return
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO firmware_retries(server_id,catalog_path,job_id)
		SELECT server_id, coalesce(json_extract(payload,'$.catalog_path'),''), id FROM jobs WHERE id=?`, jid); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not save firmware retry requirement"})
		return
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM firmware_uploads WHERE job_id=?", jid); err != nil || tx.Commit() != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not save local dismissal"})
		return
	}
	h.hub.Emit("job_update", id, gin.H{"job_id": jid, "finished": true, "status": "failed", "message": message, "local_only": true})
	c.Status(http.StatusNoContent)
}

// GetIDRACJobs returns the live iDRAC job queue (not our local DB).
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

// DeleteIDRACJob targets only the selected remote resource. Local tracking
// stays intact until the poller observes a terminal state or confirmed removal.
func (h *JobsHandler) DeleteIDRACJob(c *gin.Context) {
	id, jid := c.Param("id"), c.Param("jid")
	var req struct {
		Confirm bool   `json:"confirm_delete"`
		State   string `json:"state"`
	}
	if !redfish.ValidJobID(jid) || c.ShouldBindJSON(&req) != nil || !req.Confirm {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Confirm deletion of one iDRAC job."})
		return
	}
	release, ok := lockJobQueue(c, id)
	if !ok {
		return
	}
	defer release()
	client, err := buildClient(h.db, id)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "could not connect to this server"})
		return
	}
	ctx, cancel := jobMutationContext(c.Request.Context())
	defer cancel()
	client = client.WithContext(ctx)
	current, err := client.GetJob(jid)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	if current.JobState != req.State {
		c.JSON(http.StatusConflict, gin.H{"error": "The iDRAC job changed. Refresh and check its state before deleting."})
		return
	}
	if err := client.DeleteJob(jid, false); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.Status(http.StatusNoContent)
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
		if err := client.WithContext(ctx).DeleteJob(*job.IDRACJobID, terminal); err != nil &&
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
	if err := h.db.Select(&jobs, `SELECT id FROM jobs WHERE server_id=? AND status IN ('queued','running')
		AND NOT (type='firmware_update' AND idrac_job_id IS NULL AND EXISTS
			(SELECT 1 FROM firmware_uploads WHERE job_id=jobs.id))`, id); err != nil {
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
