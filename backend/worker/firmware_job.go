package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/dell-infra-manager/backend/crypto"
	"github.com/dell-infra-manager/backend/database"
	"github.com/dell-infra-manager/backend/models"
	"github.com/dell-infra-manager/backend/redfish"
)

const dellDownloadBase = "https://downloads.dell.com/"
const maxFirmwarePackageSize = int64(1024 * 1024 * 1024)

// firmwareJobWorker continuously processes queued firmware update jobs.
func (p *Pool) firmwareJobWorker(ctx context.Context) {
	p.recoverInterruptedFirmwareJobs()
	if err := removeInterruptedDownloads(filepath.Dir(p.cfg.Database.Path)); err != nil {
		log.Printf("cleanup interrupted firmware downloads: %v", err)
	}
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.processNextFirmwareJob(ctx)
		}
	}
}

func (p *Pool) recoverInterruptedFirmwareJobs() {
	now := time.Now()
	result, err := p.db.Exec(`UPDATE jobs SET status=?, result=?, finished_at=?
		WHERE type=? AND status=? AND idrac_job_id IS NULL
		AND NOT EXISTS (SELECT 1 FROM firmware_uploads WHERE job_id=jobs.id)`,
		string(models.JobStatusFailed),
		"appliance stopped while this firmware job was running; inspect the iDRAC job queue before retrying",
		now, string(models.JobTypeFirmwareUpdate), string(models.JobStatusRunning))
	if err != nil {
		log.Printf("recover interrupted firmware jobs: %v", err)
		return
	}
	if rows, _ := result.RowsAffected(); rows > 0 {
		log.Printf("marked %d interrupted firmware job(s) as failed", rows)
	}

	// A crash can leave a journal even if no bytes reached iDRAC. Provide a
	// local recovery path immediately, even when the server is unreachable.
	var pending []models.Job
	if err := p.db.Select(&pending, `SELECT j.* FROM jobs j JOIN firmware_uploads u ON u.job_id=j.id
		WHERE j.status='running' AND j.idrac_job_id IS NULL AND j.result IS NULL`); err != nil {
		log.Printf("load interrupted uploads: %v", err)
		return
	}
	for _, job := range pending {
		p.markUploadUncertain(context.Background(), job)
	}
}

func (p *Pool) processNextFirmwareJob(ctx context.Context) {
	var job models.Job
	if err := p.db.GetContext(ctx, &job, `SELECT j.* FROM jobs j WHERE j.type=? AND j.status=?
		AND NOT EXISTS (SELECT 1 FROM jobs pending JOIN firmware_uploads u ON u.job_id=pending.id
			WHERE pending.server_id=j.server_id AND pending.status='running' AND pending.idrac_job_id IS NULL)
		ORDER BY j.created_at LIMIT 1`, models.JobTypeFirmwareUpdate, models.JobStatusQueued); err != nil {
		return
	}
	release, ok := database.TryLockJobQueue(job.ServerID)
	if !ok {
		return
	}
	defer release()
	result, err := p.db.ExecContext(ctx, `UPDATE jobs SET status=?, started_at=? WHERE id=? AND status=?`,
		string(models.JobStatusRunning), time.Now(), job.ID, string(models.JobStatusQueued))
	if err != nil {
		log.Printf("firmware job[%s] claim failed: %v", job.ID, err)
		return
	}
	if rows, _ := result.RowsAffected(); rows != 1 {
		return
	}
	p.executeFirmwareJob(ctx, job)
}

func (p *Pool) executeFirmwareJob(ctx context.Context, job models.Job) {
	p.hub.Emit("job_update", job.ServerID, map[string]interface{}{
		"job_id": job.ID, "status": "running", "percent": 0,
	})

	var payload models.FirmwareUpdatePayload
	if err := json.Unmarshal([]byte(job.Payload), &payload); err != nil {
		p.failJob(job, "invalid payload: "+err.Error())
		return
	}

	client, err := p.buildClientForServer(job.ServerID)
	if err != nil {
		p.failJob(job, "build client: "+err.Error())
		return
	}

	// Download DUP file from Dell
	p.hub.Emit("job_update", job.ServerID, map[string]interface{}{
		"job_id": job.ID, "status": "running", "percent": 10, "message": "Downloading DUP...",
	})
	firmwareDir := filepath.Dir(p.cfg.Database.Path)
	dupFile, size, filename, err := downloadDUP(ctx, payload.CatalogPath, firmwareDir)
	if err != nil {
		if ctx.Err() == nil {
			p.failJob(job, "download DUP: "+err.Error())
		}
		return
	}
	defer func() {
		name := dupFile.Name()
		_ = dupFile.Close()
		_ = os.Remove(name)
	}()

	p.stageFirmware(ctx, client, job, payload, filename, dupFile, size)
}

const uncertainFirmwareUpload = "Firmware upload outcome unknown. Further uploads are paused for this server. Check the iDRAC queue before dismissing locally."

// Only infer a match close to the upload. A later update of the same
// component could belong to another administrator. A direct Location is authoritative.
const firmwareMatchWindow = 5 * time.Minute

func (p *Pool) stageFirmware(ctx context.Context, client *redfish.Client, job models.Job, payload models.FirmwareUpdatePayload, filename string, data io.Reader, size int64) {
	client = client.WithContext(ctx)
	queue, err := client.GetCompleteJobQueue()
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		p.failJob(job, "Firmware was not uploaded. Could not read the complete iDRAC job queue: "+err.Error())
		return
	}
	previous := make(map[string]bool, len(queue))
	for _, remote := range queue {
		previous[remote.ID] = true
	}

	// Persist the pre-upload snapshot before any bytes are sent. The journal
	// survives a lost response and a restart without retrying the upload.
	snapshot, _ := json.Marshal(previous)
	started := time.Now().Unix()
	if _, err := p.db.ExecContext(ctx, `INSERT INTO firmware_uploads (job_id, previous_job_ids, upload_started) VALUES (?, ?, ?)`,
		job.ID, string(snapshot), started); err != nil {
		if ctx.Err() == nil {
			p.failJob(job, "save firmware upload snapshot: "+err.Error())
		}
		return
	}

	p.hub.Emit("job_update", job.ServerID, map[string]any{
		"job_id": job.ID, "status": "running", "percent": 40, "message": "Uploading to iDRAC...",
	})
	location, err := client.UploadFirmware(filename, data, size, "OnReset")
	if err == nil {
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		p.trackFirmwareJob(saveCtx, job, location)
		return
	}
	if ctx.Err() != nil {
		// The journal and running row let the next process check iDRAC.
		return
	}
	if errors.Is(err, redfish.ErrFirmwareUploadUnknown) {
		log.Printf("firmware job[%s]: %v", job.ID, err)
		if !p.matchFirmwareUpload(ctx, client, job, payload, previous, started) {
			p.markUploadUncertain(ctx, job)
		}
		return
	}
	p.failJob(job, "upload firmware: "+err.Error())
}

// recoverPendingFirmwareUpload runs from the per-server poller. Hold the same
// lock as upload and queue clear so a second upload cannot be misidentified.
func (p *Pool) recoverPendingFirmwareUpload(ctx context.Context, client *redfish.Client, serverID string) {
	release, ok := database.TryLockJobQueue(serverID)
	if !ok {
		return
	}
	defer release()

	var pending struct {
		models.Job
		Snapshot string `db:"previous_job_ids"`
		Started  int64  `db:"upload_started"`
	}
	if err := p.db.GetContext(ctx, &pending, `SELECT j.*, u.previous_job_ids, u.upload_started
		FROM jobs j JOIN firmware_uploads u ON u.job_id=j.id
		WHERE j.server_id=? AND j.status='running' AND j.idrac_job_id IS NULL
		ORDER BY j.created_at LIMIT 1`, serverID); err != nil {
		return
	}
	if pending.Result == nil {
		p.markUploadUncertain(ctx, pending.Job)
	}
	if !withinMatchWindow(pending.Started) {
		return
	}
	var payload models.FirmwareUpdatePayload
	var previous map[string]bool
	if err := json.Unmarshal([]byte(pending.Snapshot), &previous); err != nil {
		log.Printf("firmware job[%s] has an invalid upload snapshot", pending.ID)
		return
	}
	if err := json.Unmarshal([]byte(pending.Payload), &payload); err != nil {
		log.Printf("firmware job[%s] recover upload payload: %v", pending.ID, err)
		return
	}
	p.matchFirmwareUpload(ctx, client, pending.Job, payload, previous, pending.Started)
}

func withinMatchWindow(started int64) bool {
	age := time.Since(time.Unix(started, 0))
	return age >= 0 && age < firmwareMatchWindow
}

func (p *Pool) matchFirmwareUpload(ctx context.Context, client *redfish.Client, job models.Job, payload models.FirmwareUpdatePayload, previous map[string]bool, started int64) bool {
	if previous == nil || !withinMatchWindow(started) {
		return false
	}
	queue, err := client.GetCompleteJobQueue()
	if err != nil || !withinMatchWindow(started) {
		return false
	}
	id := findUploadedFirmwareJob(payload, previous, queue)
	if id == "" {
		return false
	}
	return p.trackFirmwareJob(ctx, job, id)
}

func (p *Pool) markUploadUncertain(ctx context.Context, job models.Job) {
	res, err := p.db.ExecContext(ctx, `UPDATE jobs SET result=? WHERE id=? AND status='running'
		AND type='firmware_update' AND idrac_job_id IS NULL AND result IS NULL
		AND EXISTS (SELECT 1 FROM firmware_uploads WHERE job_id=jobs.id)`, uncertainFirmwareUpload, job.ID)
	if err != nil {
		log.Printf("firmware job[%s] record uncertain upload: %v", job.ID, err)
		return
	}
	if count, _ := res.RowsAffected(); count == 1 {
		p.notif.SendAsync("firmware_uncertain", job.ID, "[Dell iDRAC Manager] Firmware upload outcome unknown",
			fmt.Sprintf("Firmware job %s for server %s. %s", job.ID, job.ServerID, uncertainFirmwareUpload))
		p.hub.Emit("job_update", job.ServerID, map[string]any{
			"job_id": job.ID, "status": "running", "percent": 40, "outcome_unknown": true,
		})
	}
}

func findUploadedFirmwareJob(payload models.FirmwareUpdatePayload, previous map[string]bool, queue []redfish.IDRACJob) string {
	var candidate redfish.IDRACJob
	for _, remote := range queue {
		if previous[remote.ID] {
			continue
		}
		if !strings.EqualFold(remote.JobType, "FirmwareUpdate") &&
			!strings.HasPrefix(strings.ToLower(remote.Name), "firmware update:") {
			continue
		}
		if candidate.ID != "" {
			return "" // Multiple new uploads cannot be correlated safely.
		}
		candidate = remote
	}
	_, component, _ := strings.Cut(candidate.Name, ":")
	_, filename, _ := validatedDellDownloadURL(payload.CatalogPath)
	if (payload.Component != "" && strings.EqualFold(strings.TrimSpace(component), strings.TrimSpace(payload.Component))) ||
		(filename != "" && strings.Contains(strings.ToLower(candidate.Name), strings.ToLower(filename))) {
		return candidate.ID
	}
	return ""
}

func (p *Pool) trackFirmwareJob(ctx context.Context, job models.Job, location string) bool {
	res, err := p.db.ExecContext(ctx, `UPDATE jobs SET idrac_job_id=?, result=NULL WHERE id=? AND status='running'`,
		location, job.ID)
	if err != nil {
		log.Printf("firmware job[%s] could not save iDRAC job reference %s: %v", job.ID, location, err)
		return false
	}
	if count, _ := res.RowsAffected(); count != 1 {
		return false
	}
	p.removeFirmwareUploadSnapshot(job.ID)
	p.hub.Emit("job_update", job.ServerID, map[string]any{
		"job_id": job.ID, "status": "running", "percent": 40,
		"idrac_location": location, "message": "Firmware staged on iDRAC.",
	})
	log.Printf("firmware job[%s] iDRAC location: %s", job.ID, location)
	return true
}

func (p *Pool) removeFirmwareUploadSnapshot(id string) {
	if _, err := p.db.Exec(`DELETE FROM firmware_uploads WHERE job_id=?`, id); err != nil {
		log.Printf("firmware job[%s] remove upload snapshot: %v", id, err)
	}
}

func (p *Pool) failJob(job models.Job, reason string) {
	if _, err := p.db.Exec(`UPDATE jobs SET status=?, result=?, finished_at=? WHERE id=?`,
		models.JobStatusFailed, reason, time.Now(), job.ID); err != nil {
		log.Printf("record firmware job[%s] failure: %v", job.ID, err)
		return
	}
	p.removeFirmwareUploadSnapshot(job.ID)
	p.hub.Emit("job_update", job.ServerID, map[string]any{
		"job_id": job.ID, "status": "Failed", "finished": true, "message": reason,
	})
	p.notif.SendAsync("job_failed", job.ID,
		"[Dell iDRAC Manager] Firmware update failed",
		fmt.Sprintf("Firmware job %s for server %s failed.\n\n%s", job.ID, job.ServerID, reason))
}

func removeInterruptedDownloads(dir string) error {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var cleanupErr error
	for _, entry := range entries {
		name := entry.Name()
		if entry.Type().IsRegular() && strings.HasPrefix(name, ".firmware-") && strings.HasSuffix(name, ".dup") {
			if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
				cleanupErr = errors.Join(cleanupErr, err)
			}
		}
	}
	return cleanupErr
}

func downloadDUP(ctx context.Context, catalogPath, tempDir string) (*os.File, int64, string, error) {
	downloadURL, filename, err := validatedDellDownloadURL(catalogPath)
	if err != nil {
		return nil, 0, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return nil, 0, "", err
	}
	client := &http.Client{Timeout: 20 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, 0, "", fmt.Errorf("download failed: %d", resp.StatusCode)
	}
	if resp.ContentLength > maxFirmwarePackageSize {
		return nil, 0, "", fmt.Errorf("firmware package is too large: %d bytes", resp.ContentLength)
	}
	if err := os.MkdirAll(tempDir, 0o750); err != nil {
		return nil, 0, "", err
	}
	f, err := os.CreateTemp(tempDir, ".firmware-*.dup")
	if err != nil {
		return nil, 0, "", err
	}
	cleanup := func(e error) (*os.File, int64, string, error) {
		name := f.Name()
		_ = f.Close()
		_ = os.Remove(name)
		return nil, 0, "", e
	}
	written, err := io.Copy(f, io.LimitReader(resp.Body, maxFirmwarePackageSize+1))
	if err != nil {
		return cleanup(err)
	}
	if written > maxFirmwarePackageSize {
		return cleanup(fmt.Errorf("firmware package exceeds %d bytes", maxFirmwarePackageSize))
	}
	if written == 0 {
		return cleanup(fmt.Errorf("firmware package is empty"))
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return cleanup(err)
	}
	return f, written, filename, nil
}

func validatedDellDownloadURL(catalogPath string) (string, string, error) {
	if strings.Contains(catalogPath, "\\") {
		return "", "", fmt.Errorf("invalid catalog path")
	}
	rel, err := url.Parse(strings.TrimSpace(catalogPath))
	if err != nil || rel.IsAbs() || rel.Host != "" || rel.RawQuery != "" || rel.Fragment != "" {
		return "", "", fmt.Errorf("invalid catalog path")
	}
	for _, segment := range strings.Split(rel.Path, "/") {
		if segment == "." || segment == ".." {
			return "", "", fmt.Errorf("invalid catalog path")
		}
	}
	cleanPath := path.Clean("/" + rel.Path)
	if cleanPath == "/" {
		return "", "", fmt.Errorf("invalid catalog path")
	}
	base, _ := url.Parse(dellDownloadBase)
	rel.Path = strings.TrimPrefix(cleanPath, "/")
	return base.ResolveReference(rel).String(), path.Base(cleanPath), nil
}

func (p *Pool) buildClientForServer(serverID string) (*redfish.Client, error) {
	var s models.Server
	if err := p.db.Get(&s, `SELECT * FROM servers WHERE id = ?`, serverID); err != nil {
		return nil, err
	}
	password, err := crypto.Decrypt(s.Password)
	if err != nil {
		return nil, err
	}
	return redfish.NewClient(s.Hostname, s.Port, s.Username, password, s.TLSVerify), nil
}

// catalogUpdater downloads the Dell catalog daily at the configured hour.
func (p *Pool) catalogUpdater(ctx context.Context) {
	// Revalidate on startup in case a scheduled refresh was missed.
	p.maybeDownloadCatalog(ctx)

	for {
		now := time.Now()
		next := time.Date(now.Year(), now.Month(), now.Day(),
			p.cfg.Polling.CatalogUpdateHour, 0, 0, 0, now.Location())
		if next.Before(now) {
			next = next.AddDate(0, 0, 1)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(next)):
			p.maybeDownloadCatalog(ctx)
		}
	}
}

func (p *Pool) maybeDownloadCatalog(ctx context.Context) {
	updated, err := redfish.RevalidateCatalog(ctx, p.cfg.Dell.CatalogURL, p.cfg.Dell.CachePath)
	if err != nil {
		log.Printf("catalog: download failed: %v", err)
		return
	}
	if updated {
		log.Println("catalog: download complete")
	}
}
