package api

import (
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
	row := h.db.QueryRowContext(ctx, `SELECT `+field+`_json, `+field+`_fetched_at, bios_generation
		FROM server_cache WHERE server_id=?`, id)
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
	_, _ = h.db.ExecContext(ctx, `UPDATE server_cache SET `+field+`_json=?, `+field+`_fetched_at=?
		WHERE server_id=? AND bios_generation=?`, string(data), time.Now().Unix(), id, generation)
	c.Data(http.StatusOK, "application/json", data)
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

	location, err := client.WithContext(c.Request.Context()).SetBiosAttributes(req.Attributes, req.ApplyTime)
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
	if err := h.recordBiosJob(id, jobID, string(payload), location, now); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "iDRAC accepted the BIOS change, but its local job could not be saved"})
		return
	}

	h.hub.Emit("bios_job_created", id, gin.H{"job_id": jobID, "idrac_location": location})
	c.JSON(http.StatusAccepted, gin.H{"job_id": jobID, "idrac_location": location})
}

func (h *BiosHandler) recordBiosJob(id, jobID, payload, location string, createdAt time.Time) error {
	tx, err := h.db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT INTO jobs (id, server_id, type, status, payload, idrac_job_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		jobID, id, models.JobTypeBiosConfig, models.JobStatusQueued, payload, location, createdAt)
	if err != nil {
		return err
	}
	if err := database.InvalidateBIOS(tx, id); err != nil {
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
