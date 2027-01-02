package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/dell-infra-manager/backend/api"
	"github.com/dell-infra-manager/backend/config"
	"github.com/dell-infra-manager/backend/crypto"
	"github.com/dell-infra-manager/backend/database"
	"github.com/dell-infra-manager/backend/models"
	"github.com/dell-infra-manager/backend/redfish"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

type Pool struct {
	db    *sqlx.DB
	hub   *api.Hub
	cfg   *config.Config
	notif notificationSender
}

type notificationSender interface {
	LoadSettings() (*models.NotificationSettings, error)
	Send(event, serverID, subject, body string)
	SendAsync(event, serverID, subject, body string)
	ClearDedup(ctx context.Context, event, serverID, resetID string)
}

func New(db *sqlx.DB, hub *api.Hub, cfg *config.Config, n notificationSender) *Pool {
	return &Pool{db: db, hub: hub, cfg: cfg, notif: n}
}

// Run starts all background workers and blocks until ctx is cancelled.
func (p *Pool) Run(ctx context.Context) {
	go p.catalogUpdater(ctx)
	go p.firmwareJobWorker(ctx)
	go p.firmwareDigestWorker(ctx)
	p.serverWatcher(ctx)
}

// ── Server lifecycle ─────────────────────────────────────────────────────────

type serverWorkerState struct {
	cancel    context.CancelFunc
	updatedAt time.Time
	alive     chan struct{} // closed when the worker goroutine exits
}

// serverWatcher polls the servers table every 10 s and (re)starts a per-server
// goroutine for each row. Restart triggers: new server, server config changed
// (updated_at moved), worker died (panic).
func (p *Pool) serverWatcher(ctx context.Context) {
	running := make(map[string]*serverWorkerState)
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	start := func(s models.Server) {
		sCtx, cancel := context.WithCancel(ctx)
		alive := make(chan struct{})
		running[s.ID] = &serverWorkerState{cancel: cancel, updatedAt: s.UpdatedAt, alive: alive}
		go func() {
			defer close(alive)
			defer func() {
				if r := recover(); r != nil {
					log.Printf("poller[%s] PANIC: %v — worker died, will be restarted on next scan", s.Name, r)
				}
			}()
			p.serverWorker(sCtx, s)
		}()
	}

	isDead := func(s *serverWorkerState) bool {
		select {
		case <-s.alive:
			return true
		default:
			return false
		}
	}

	scan := func() {
		var servers []models.Server
		if err := p.db.Select(&servers, `SELECT * FROM servers`); err != nil {
			log.Printf("serverWatcher: db error: %v", err)
			return
		}
		active := make(map[string]bool)
		for _, s := range servers {
			active[s.ID] = true
			existing, ok := running[s.ID]
			switch {
			case !ok:
				log.Printf("poller[%s] starting", s.Name)
				start(s)
			case isDead(existing):
				log.Printf("poller[%s] previous worker exited, restarting", s.Name)
				delete(running, s.ID)
				start(s)
			case !existing.updatedAt.Equal(s.UpdatedAt):
				log.Printf("poller[%s] config changed, restarting", s.Name)
				existing.cancel()
				// Let the canceled worker exit before replacing it. Continue
				// scanning so other servers never wait for this worker.

			}
		}
		for id, state := range running {
			if !active[id] {
				log.Printf("poller: server %s removed, stopping", id)
				state.cancel()
				delete(running, id)
			}
		}
	}

	scan() // immediate first scan so existing servers start polling at boot
	for {
		select {
		case <-ctx.Done():
			for _, s := range running {
				s.cancel()
			}
			return
		case <-ticker.C:
			scan()
		}
	}
}

// serverWorker runs the per-server polling loop until ctx is cancelled.
func (p *Pool) serverWorker(ctx context.Context, s models.Server) {
	password, err := crypto.Decrypt(s.Password)
	if err != nil {
		log.Printf("poller[%s] decrypt error: %v", s.Name, err)
		// A stored credential cannot repair itself. Stay dormant until the server
		// row changes or the application stops, instead of restarting every scan.
		<-ctx.Done()
		return
	}
	client := redfish.NewClient(s.Hostname, s.Port, s.Username, password, s.TLSVerify).WithContext(ctx)
	var system systemPollState
	var jobMisses map[string]int

	pol := p.cfg.Polling
	systemTicker := time.NewTicker(time.Duration(pol.SystemIntervalSeconds) * time.Second)
	thermalTicker := time.NewTicker(time.Duration(pol.ThermalIntervalSeconds) * time.Second)
	powerTicker := time.NewTicker(time.Duration(pol.PowerIntervalSeconds) * time.Second)
	firmwareTicker := time.NewTicker(time.Duration(pol.FirmwareIntervalHours) * time.Hour)
	storageTicker := time.NewTicker(time.Duration(pol.StorageIntervalMinutes) * time.Minute)
	jobTicker := time.NewTicker(time.Duration(pol.JobQueueIntervalSeconds) * time.Second)
	defer systemTicker.Stop()
	defer thermalTicker.Stop()
	defer powerTicker.Stop()
	defer firmwareTicker.Stop()
	defer storageTicker.Stop()
	defer jobTicker.Stop()

	// Initial poll — fetch everything once at startup so the UI has data
	// immediately, without waiting for the storage (10 min) or firmware (6 h)
	// ticker. All polls run in parallel so a single slow iDRAC doesn't delay
	// the others.
	var wg sync.WaitGroup
	pollers := []func(){
		func() { p.pollSystem(ctx, client, s.ID, s.Name, &system) },
		func() { p.pollThermal(client, s.ID, s.Name) },
		func() { p.pollPower(client, s.ID, s.Name) },
		func() { p.pollStorage(client, s.ID, s.Name) },
		func() { p.pollFirmware(client, s.ID, s.Name) },
	}
	for _, fn := range pollers {
		wg.Add(1)
		go func(f func()) { defer wg.Done(); f() }(fn)
	}
	wg.Wait()

	for {
		select {
		case <-ctx.Done():
			return
		case <-systemTicker.C:
			p.pollSystem(ctx, client, s.ID, s.Name, &system)
		case <-thermalTicker.C:
			p.pollThermal(client, s.ID, s.Name)
		case <-powerTicker.C:
			p.pollPower(client, s.ID, s.Name)
		case <-firmwareTicker.C:
			p.pollFirmware(client, s.ID, s.Name)
		case <-storageTicker.C:
			p.pollStorage(client, s.ID, s.Name)
		case <-jobTicker.C:
			p.recoverPendingFirmwareUpload(ctx, s.ID)
			jobMisses = p.checkJobs(ctx, client, s.ID, jobMisses)
		}
	}
}

// ── Generic poll-and-cache helper ────────────────────────────────────────────

// pollAndCache fetches a value from iDRAC, marshals it to JSON, and writes it
// to the named server_cache column. Wraps everything in panic recovery so a
// single bad response doesn't kill the worker. Returns the fetched value and
// true on success; nil/false on any error.
func (p *Pool) pollAndCache(serverID, name, kind, column string, fetch func() (any, error)) (any, bool) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("poller[%s] %s PANIC: %v", name, kind, r)
		}
	}()
	value, err := fetch()
	if err != nil {
		log.Printf("poller[%s] %s error: %v", name, kind, err)
		return nil, false
	}
	data, _ := json.Marshal(value)
	q := fmt.Sprintf(`UPDATE server_cache SET %s = ? WHERE server_id = ?`, column)
	p.db.Exec(q, string(data), serverID)
	return value, true
}

// ── Individual pollers (post-processing only) ────────────────────────────────

const offlineAfterFailures = 3

type systemPollState struct {
	failures     int
	offlineAlert bool
	health       string
	hardware     *redfish.SystemInfo
}

func (p *Pool) pollSystem(ctx context.Context, client *redfish.Client, serverID, name string, state *systemPollState) {
	prevStatus, _ := p.previousStatus(serverID)
	sys, err := client.GetSystem()
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		state.failures++
		log.Printf("poller[%s] system error: %v", name, err)
		if state.failures < offlineAfterFailures {
			return
		}
		if prevStatus != "offline" {
			if _, err := p.db.ExecContext(ctx, `INSERT INTO server_cache (server_id, status) VALUES (?, 'offline')
				ON CONFLICT(server_id) DO UPDATE SET status='offline'`, serverID); err != nil {
				log.Printf("poller[%s] cache offline state: %v", name, err)
				return
			}
			p.hub.Emit("server_status", serverID, map[string]string{"status": "offline"})
			state.offlineAlert = prevStatus == "online"
		} else if state.failures == offlineAfterFailures {
			// A restarted worker must retry an outage, but a server that
			// has never been online has not transitioned to offline.
			if err := p.db.GetContext(ctx, &state.offlineAlert, "SELECT last_seen IS NOT NULL FROM server_cache WHERE server_id=?", serverID); err != nil {
				log.Printf("poller[%s] load outage history: %v", name, err)
				return
			}
		}
		if state.offlineAlert {
			p.notif.SendAsync("server_offline", serverID,
				fmt.Sprintf("[Dell iDRAC Manager] %s is OFFLINE", name),
				fmt.Sprintf("Server %q became unreachable.\n\nLast error: %v\n\nThe server may be powered off, the network connection may be down, or the iDRAC interface may be unreachable.", name, err))
		}
		return
	}
	state.failures = 0
	state.offlineAlert = false

	if state.hardware == nil {
		if client.ReadSystemHardware(sys) {
			state.hardware = sys
		}
		if ctx.Err() != nil {
			return
		}
	} else {
		sys.MemoryType = state.hardware.MemoryType
		sys.MemorySpeedMHz = state.hardware.MemorySpeedMHz
		sys.CoresPerCPU = state.hardware.CoresPerCPU
		sys.ThreadsPerCPU = state.hardware.ThreadsPerCPU
	}
	var recovered []string
	if prevStatus == "offline" {
		recovered = append(recovered, "server_offline")
	}
	if (sys.Status.Health == "OK" || sys.Status.Health == "Warning") && state.health != sys.Status.Health {
		recovered = append(recovered, "health_critical")
	}
	if err := p.cacheOnline(ctx, serverID, sys, recovered); err != nil {
		log.Printf("poller[%s] cache system state: %v", name, err)
		return
	}
	p.hub.Emit("server_status", serverID, map[string]string{"status": "online", "power_state": sys.PowerState})
	p.hub.Emit("power_state", serverID, map[string]string{"state": sys.PowerState})

	if sys.Status.Health == "Critical" {
		p.notif.SendAsync("health_critical", serverID,
			fmt.Sprintf("[Dell iDRAC Manager] %s health: CRITICAL", name),
			fmt.Sprintf("Server %q reports overall health = Critical.\n\nCheck the server's hardware sensors, drives, and power supplies via the dashboard or iDRAC web UI.", name))
	}
	if sys.Status.Health != "" {
		state.health = sys.Status.Health
	}
}

// Save recovery and its pending alert resets together. SMTP stays outside
// the transaction and in queue order, including sends already in flight.
func (p *Pool) cacheOnline(ctx context.Context, serverID string, sys *redfish.SystemInfo, recovered []string) error {
	data, err := json.Marshal(sys)
	if err != nil {
		return err
	}
	const query = `INSERT INTO server_cache (server_id, system_json, last_seen, status)
		VALUES (?, ?, ?, 'online') ON CONFLICT(server_id) DO UPDATE
		SET system_json=excluded.system_json, last_seen=excluded.last_seen, status='online'`
	if len(recovered) == 0 {
		_, err := p.db.ExecContext(ctx, query, serverID, string(data), time.Now())
		return err
	}
	tx, err := p.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, query, serverID, string(data), time.Now()); err != nil {
		return err
	}
	resetID := uuid.NewString()
	for _, event := range recovered {
		if _, err := tx.ExecContext(ctx, `INSERT INTO notification_resets(server_id,event,reset_id) VALUES (?,?,?)
			ON CONFLICT(server_id,event) DO UPDATE SET reset_id=excluded.reset_id`, serverID, event, resetID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, event := range recovered {
		p.notif.ClearDedup(ctx, event, serverID, resetID)
	}
	return nil
}

func (p *Pool) previousStatus(serverID string) (string, error) {
	var s string
	err := p.db.Get(&s, `SELECT status FROM server_cache WHERE server_id = ?`, serverID)
	return s, err
}

func (p *Pool) pollThermal(client *redfish.Client, serverID, name string) {
	v, ok := p.pollAndCache(serverID, name, "thermal", "thermal_json",
		func() (any, error) { return client.GetThermal() })
	if !ok {
		return
	}
	t := v.(*redfish.ThermalInfo)
	p.hub.Emit("thermal_update", serverID, map[string]float64{"inlet_temp": findInletReading(t.Temperatures)})
}

func (p *Pool) pollPower(client *redfish.Client, serverID, name string) {
	p.pollAndCache(serverID, name, "power", "power_json",
		func() (any, error) { return client.GetPower() })
}

func (p *Pool) pollFirmware(client *redfish.Client, serverID, name string) {
	p.pollAndCache(serverID, name, "firmware", "firmware_json",
		func() (any, error) { return client.GetFirmwareInventory() })
}

func (p *Pool) pollStorage(client *redfish.Client, serverID, name string) {
	p.pollAndCache(serverID, name, "storage", "storage_json",
		func() (any, error) { return client.GetStorage() })
}

// ── Job tracking ─────────────────────────────────────────────────────────────

// checkJobs polls iDRAC for the status of each locally-tracked job in
// queued/running state, updates the DB, and broadcasts via WebSocket.
func (p *Pool) checkJobs(ctx context.Context, client *redfish.Client, serverID string, misses map[string]int) map[string]int {
	var jobs []models.Job
	if err := p.db.SelectContext(ctx, &jobs, `SELECT * FROM jobs WHERE server_id=?
		AND status IN ('queued','running') AND idrac_job_id IS NOT NULL`, serverID); err != nil {
		return misses
	}

	nextMisses := make(map[string]int)
	for _, job := range jobs {
		iJob, err := client.GetJob(*job.IDRACJobID)
		if errors.Is(err, redfish.ErrJobGone) {
			const confirmationMisses = 3
			nextMisses[job.ID] = misses[job.ID] + 1
			if nextMisses[job.ID] < confirmationMisses || client.ConfirmJobAbsent(*job.IDRACJobID) != nil {
				continue
			}
			iJob = &redfish.IDRACJob{ID: *job.IDRACJobID, Name: string(job.Type), JobState: "Removed", Message: err.Error()}
		} else if err != nil {
			continue
		}
		update := map[string]any{
			"job_id": job.ID, "status": iJob.JobState,
			"percent": iJob.PercentComplete, "message": iJob.Message,
		}
		if !redfish.IsJobDone(iJob.JobState) {
			p.hub.Emit("job_update", serverID, update)
			continue
		}

		success := iJob.JobState == "Completed"
		status := models.JobStatusFailed
		if success {
			status = models.JobStatusDone
		}
		result, _ := json.Marshal(iJob)
		changed, err := p.finishTrackedJob(ctx, job, status, string(result))
		if err != nil {
			log.Printf("finish tracked job[%s]: %v", job.ID, err)
			continue
		}
		if !changed {
			continue
		}
		delete(nextMisses, job.ID)
		update["finished"] = true
		p.hub.Emit("job_update", serverID, update)
		if job.Type == models.JobTypeBiosConfig {
			p.hub.Emit("bios_job_done", serverID, map[string]any{"job_id": job.ID, "success": success})
		}
		if !success {
			p.notif.SendAsync("job_failed", job.ID,
				fmt.Sprintf("[Dell iDRAC Manager] Job FAILED: %s", iJob.Name),
				fmt.Sprintf("Job %q on server %s failed.\n\niDRAC message:\n%s\n\nLocal job ID: %s\niDRAC job ID: %s",
					iJob.Name, serverID, iJob.Message, job.ID, iJob.ID))
		}
	}
	return nextMisses
}

func (p *Pool) finishTrackedJob(ctx context.Context, job models.Job, status models.JobStatus, result string) (bool, error) {
	tx, err := p.db.BeginTxx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `UPDATE jobs SET status=?, result=?, finished_at=?
		WHERE id=? AND status IN ('queued','running')`, status, result, time.Now(), job.ID)
	if err != nil {
		return false, err
	}
	if rows, err := res.RowsAffected(); err != nil || rows == 0 {
		return false, err
	}
	if job.Type == models.JobTypeBiosConfig || job.Type == models.JobTypeFirmwareUpdate {
		if err := database.InvalidateBIOS(ctx, tx, job.ServerID); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// ── Helpers ──────────────────────────────────────────────────────────────────

// findInletReading picks an inlet/ambient temperature from a Redfish sensor
// list, tolerating the various names iDRAC uses across firmware/chassis
// generations: "Inlet Temp", "System Inlet Temp", "Ambient Temp", etc.
func findInletReading(temps []redfish.TempSensor) float64 {
	for _, t := range temps {
		if t.Name == "Inlet Temp" {
			return t.ReadingCelsius
		}
	}
	for _, t := range temps {
		lower := strings.ToLower(t.Name)
		if strings.Contains(lower, "inlet") || strings.Contains(lower, "ambient") {
			return t.ReadingCelsius
		}
	}
	return 0
}
