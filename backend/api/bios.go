package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/dell-infra-manager/backend/database"
	"github.com/dell-infra-manager/backend/models"
	"github.com/dell-infra-manager/backend/redfish"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

type BiosHandler struct {
	db  *sqlx.DB
	hub *Hub
	ttl time.Duration
}

func NewBiosHandler(db *sqlx.DB, hub *Hub, intervalHours int) *BiosHandler {
	return &BiosHandler{db: db, hub: hub, ttl: time.Duration(intervalHours) * time.Hour}
}

func (h *BiosHandler) GetBios(c *gin.Context) {
	h.getCached(c, "bios", func(client *redfish.Client) (any, error) { return client.GetBios() })
}

func (h *BiosHandler) GetBiosRegistry(c *gin.Context) {
	h.getCached(c, "bios_registry", func(client *redfish.Client) (any, error) { return client.GetBiosRegistry() })
}

func (h *BiosHandler) getCached(c *gin.Context, field string, fetch func(*redfish.Client) (any, error)) {
	id := c.Param("id")
	ctx := c.Request.Context()
	var val *string
	var fetchedAt *int64
	var generation int
	row := h.db.QueryRowContext(ctx, `SELECT c.`+field+`_json, m.`+field+`_fetched_at, COALESCE(m.generation, 0)
		FROM servers s LEFT JOIN server_cache c ON c.server_id=s.id
		LEFT JOIN bios_cache_metadata m ON m.server_id=s.id WHERE s.id=?`, id)
	if err := row.Scan(&val, &fetchedAt, &generation); err == nil && val != nil && fetchedAt != nil &&
		*fetchedAt <= time.Now().Unix() && time.Since(time.Unix(*fetchedAt, 0)) < h.ttl {
		c.Data(http.StatusOK, "application/json", []byte(*val))
		return
	}

	client, err := buildClient(h.db, id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "server not found"})
		return
	}
	value, err := fetch(client.WithContext(ctx))
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	data, err := json.Marshal(value)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not encode BIOS data"})
		return
	}
	_ = h.cacheBIOS(ctx, id, field, string(data), generation)
	c.Data(http.StatusOK, "application/json", data)
}

func (h *BiosHandler) cacheBIOS(ctx context.Context, id, field, data string, generation int) error {
	tx, err := h.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Record freshness only if the fetch started after the last invalidation.
	res, err := tx.ExecContext(ctx, `INSERT INTO bios_cache_metadata (server_id, `+field+`_fetched_at)
		SELECT id, ? FROM servers WHERE id=? AND COALESCE((
			SELECT generation FROM bios_cache_metadata WHERE server_id=servers.id), 0)=?
		ON CONFLICT(server_id) DO UPDATE SET `+field+`_fetched_at=excluded.`+field+`_fetched_at`,
		time.Now().Unix(), id, generation)
	if err != nil {
		return err
	}
	if rows, err := res.RowsAffected(); err != nil || rows == 0 {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO server_cache (server_id, `+field+`_json) VALUES (?, ?)
		ON CONFLICT(server_id) DO UPDATE SET `+field+`_json=excluded.`+field+`_json`, id, data); err != nil {
		return err
	}
	return tx.Commit()
}

func (h *BiosHandler) SetBiosSettings(c *gin.Context) {
	id := c.Param("id")
	var req models.BiosSettingsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if req.ApplyTime == "" {
		req.ApplyTime = "OnReset"
	}
	if req.ApplyTime != "OnReset" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "only OnReset is allowed; this application never requests an immediate BIOS apply"})
		return
	}

	release, ok := lockJobQueue(c, id)
	if !ok {
		return
	}
	defer release()

	client, err := buildClient(h.db, id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "server not found"})
		return
	}

	ctx, cancel := jobMutationContext(c.Request.Context())
	defer cancel()
	location, err := client.WithContext(ctx).SetBiosAttributes(req.Attributes, req.ApplyTime)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}

	// Record job in local DB
	payload, _ := json.Marshal(models.BiosConfigPayload{
		Attributes: req.Attributes,
		ApplyTime:  req.ApplyTime,
	})
	jobID := uuid.New().String()
	now := time.Now()
	if err := h.recordBiosJob(ctx, id, jobID, string(payload), location, now); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "iDRAC accepted the BIOS change, but its local job could not be saved"})
		return
	}

	h.hub.Emit("bios_job_created", id, gin.H{"job_id": jobID, "idrac_location": location})
	c.JSON(http.StatusAccepted, gin.H{"job_id": jobID, "idrac_location": location})
}

func (h *BiosHandler) recordBiosJob(ctx context.Context, id, jobID, payload, location string, createdAt time.Time) error {
	tx, err := h.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO jobs (id, server_id, type, status, payload, idrac_job_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		jobID, id, models.JobTypeBiosConfig, models.JobStatusQueued, payload, location, createdAt)
	if err != nil {
		return err
	}
	if err := database.InvalidateBIOS(ctx, tx, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (h *BiosHandler) GetPending(c *gin.Context) {
	id := c.Param("id")
	jobs := []models.Job{} // not nil — JSON `[]` instead of `null`
	h.db.Select(&jobs, `SELECT * FROM jobs WHERE server_id = ? AND type = ? AND status IN ('queued','running')
		ORDER BY created_at DESC`, id, string(models.JobTypeBiosConfig))
	c.JSON(http.StatusOK, jobs)
}
