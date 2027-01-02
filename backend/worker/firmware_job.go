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

// A tracked job may still be missing from the iDRAC queue. Check local
// uploads under the same server lock as the preflight and POST.
func (p *Pool) checkPendingUploads(ctx context.Context, job models.Job, payload models.FirmwareUpdatePayload, filename string) error {
	// Recheck under the server lock: this row may predate the dismissal.
	if err := database.CheckFirmwareRetry(ctx, p.db, job.ServerID, payload.CatalogPath, payload.ConfirmRetryOf); err != nil {
		return err
	}
	var pending []models.Job
	if err := p.db.SelectContext(ctx, &pending, `SELECT * FROM jobs WHERE server_id=? AND id<>?
		AND type='firmware_update' AND status='running'`, job.ServerID, job.ID); err != nil {
		return fmt.Errorf("cannot verify local firmware jobs: %w", err)
	}
	for _, other := range pending {
		var prior models.FirmwareUpdatePayload
		if other.IDRACJobID == nil || *other.IDRACJobID == "" || json.Unmarshal([]byte(other.Payload), &prior) != nil {
			return fmt.Errorf("check unresolved local firmware job %s", other.ID)
		}
		_, previousFile, err := validatedDellDownloadURL(prior.CatalogPath)
		if err != nil || strings.TrimSpace(prior.Component) == "" || strings.TrimSpace(payload.Component) == "" ||
			strings.EqualFold(strings.TrimSpace(prior.Component), strings.TrimSpace(payload.Component)) ||
			strings.EqualFold(previousFile, filename) {
			return fmt.Errorf("firmware job %s may already target this component or package; check the iDRAC queue", other.ID)
		}
	}
	return nil
}

func (p *Pool) stageFirmware(ctx context.Context, client *redfish.Client, job models.Job, payload models.FirmwareUpdatePayload, filename string, data io.Reader, size int64) {
	if err := p.checkPendingUploads(ctx, job, payload, filename); err != nil {
		if ctx.Err() == nil {
			p.failJob(job, "Firmware was not uploaded. "+err.Error())
		}
		return
	}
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
		// A display name cannot rule out a firmware match. Do not rely on
		// spelling, version, or an earlier local dismissal to allow a retry.
		if !redfish.IsJobDone(remote.JobState) {
			p.failJob(job, fmt.Sprintf("Firmware was not uploaded. Check pending iDRAC job %s (%s) before retrying.", remote.ID, remote.Name))
			return
		}
		previous[strings.ToLower(remote.ID)] = true
	}

	// Persist the pre-upload snapshot before any bytes are sent. The journal
	// survives a lost response and a restart without retrying the upload.
	snapshot, _ := json.Marshal(previous)
	if err := p.journalUpload(ctx, job, string(snapshot), payload.ConfirmRetryOf); err != nil {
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
		if previous[strings.ToLower(path.Base(location))] || !p.trackFirmwareJob(saveCtx, job, location) {
			p.markUploadUncertain(saveCtx, job)
		}
		return
	}
	if ctx.Err() != nil {
		// Recovery will surface the journal for manual inspection.
		return
	}
	if errors.Is(err, redfish.ErrFirmwareUploadUnknown) {
		log.Printf("firmware job[%s]: %v", job.ID, err)
		p.markUploadUncertain(ctx, job)
		return
	}
	p.failJob(job, "upload firmware: "+err.Error())
}

// A confirmation covers one POST. Consume it with the journal so even
// another queued copy of the same request cannot reuse it.
func (p *Pool) journalUpload(ctx context.Context, job models.Job, snapshot, confirmed string) error {
	tx, err := p.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO firmware_uploads (job_id, previous_job_ids) VALUES (?, ?)`,
		job.ID, snapshot); err != nil {
		return err
	}
	if confirmed != "" {
		res, err := tx.ExecContext(ctx, `UPDATE firmware_retries SET job_id=? WHERE server_id=? AND job_id=?`, job.ID, job.ServerID, confirmed)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errors.New("retry confirmation expired")
		}
	}
	return tx.Commit()
}

// Retry a failed journal notification without inferring a remote job ID.
// A queue entry, even immediately after a POST, can be another user's upload.
func (p *Pool) recoverPendingFirmwareUpload(ctx context.Context, serverID string) {
	release, ok := database.TryLockJobQueue(serverID)
	if !ok {
		return
	}
	defer release()
	var pending models.Job
	if err := p.db.GetContext(ctx, &pending, `SELECT j.* FROM jobs j JOIN firmware_uploads u ON u.job_id=j.id
		WHERE j.server_id=? AND j.status='running' AND j.idrac_job_id IS NULL AND j.result IS NULL
		ORDER BY j.created_at LIMIT 1`, serverID); err == nil {
		p.markUploadUncertain(ctx, pending)
	}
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
