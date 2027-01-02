# dell-infra-manager

Self-hosted Dell PowerEdge / iDRAC9 management tool. Replaces Dell OpenManage
Enterprise for homelab and small-business setups — single static Go binary,
embedded SvelteKit UI, talks Redfish straight to iDRAC.

## Quick start — three options

### 1. Proxmox LXC appliance (recommended for resilience)

Run on your Proxmox PVE host shell:

```bash
bash <(curl -fsSL https://raw.githubusercontent.com/traktuner/dell-infra-manager/master/appliance/install-proxmox.sh)
```

Boots in ~5 seconds, ~80 MB on disk, ~50 MB RAM idle. Survives reboots of
your Docker host because it doesn't depend on it. See
[`appliance/README.md`](appliance/README.md).

### 2. Docker

```bash
docker run -d --name dell-infra-manager \
  -p 8080:8080 \
  -v /srv/dell-infra-manager:/data \
  ghcr.io/traktuner/dell-infra-manager:latest
```

### 3. Bare binary

Download from [Releases](https://github.com/traktuner/dell-infra-manager/releases)
and run from any directory containing a writable `data/` folder.

## Features

- Live Redfish polling (system / thermal / power / storage / firmware) per server
- KVM via noVNC — auto-enables iDRAC VNC over WebSocket-TCP-tunnel
- SSH Serial-Over-LAN console fallback for non-Enterprise iDRACs
- BIOS read + write with pending-changes tracking
- Firmware comparison against the official Dell catalog (`Catalog.xml.gz`),
  matching by Dell `componentID` ↔ Redfish `SoftwareId`
- Bulk power actions and bulk firmware updates across the fleet
- WebSocket push for thermal / job status / power-state changes

## iDRAC connection security

Enable **Verify TLS Certificate** for each iDRAC that presents a certificate
trusted by the appliance and matching the configured hostname. The option
remains off by default for existing and factory-configured iDRAC certificates.

The SSH console stores the host key fingerprint and key type on first contact.
Make the first connection on a trusted network. SSH refuses a different key
before sending the iDRAC password. With proxy authentication enabled, open
**Check SSH host key** after the SSH console disconnects to see the saved and
current fingerprints. Verify the current fingerprint directly on your iDRAC,
then select **Forget old key and trust verified key** to replace the saved key
and reconnect.

With proxy authentication disabled, the web console cannot inspect or replace
SSH host keys. For a legitimate change, use this manual recovery procedure.

1. Verify the new SHA256 fingerprint and key type directly on the intended
   iDRAC through a trusted channel. Stop if you cannot verify the change.
2. Stop the manager and back up its SQLite database (default
   `/data/database.sqlite`). Open the database with SQLite and identify the
   exact saved entry with
   `SELECT server_id, host, fingerprint, key_type FROM console_host_keys;`.
3. Replace only the matching pin. Substitute the verified values and the
   exact saved server ID, host including port, and old fingerprint below.
   Check that exactly one row changed before committing. Otherwise roll back.

   ```sql
   BEGIN;
   UPDATE console_host_keys
      SET fingerprint = '<verified SHA256 fingerprint>', key_type = '<verified key type>'
    WHERE server_id = '<server ID>' AND host = '<saved host:port>'
      AND fingerprint = '<old SHA256 fingerprint>';
   SELECT changes();
   ```

4. Run `COMMIT;` for one changed row or `ROLLBACK;` otherwise. Restart the
   manager and reconnect. If the key still differs, verify it again before
   making another change.

## Firmware uploads

Before uploading, the manager checks for unresolved local uploads and asks
iDRAC for the job queue. All jobs must fit in one complete, counted response
and have reached a terminal state. A pending job can refer to the same
package under a different name. The manager stops the upload and reports
the job to check. The Jobs view can still display multiple pages, but those
pages cannot confirm that a job disappeared.

A lost response, gateway error or restart during upload can leave the outcome
unknown. The manager pauses uploads for that server and sends one alert if
job alerts are enabled. It only tracks a job returned directly by the upload.
The returned job or task must be on this controller, absent from the
pre-upload snapshot and match the ID returned by polling. Only a matching
`Completed` result counts as success. The manager never infers ownership
from a job that appears later.

Inspect the iDRAC queue and confirm that it is safe to resume uploads.
In **Jobs**, choose **Dismiss locally** and confirm. This marks the local
record as failed. Each queued upload must still pass the checks above. Dismissal does not
contact iDRAC, clear its queue or cancel any remote update. The API requires
`POST /api/v1/servers/{id}/jobs/{jid}/dismiss` with
`{"confirm_local_only":true}`. A job already linked to iDRAC cannot be dismissed.

An empty queue alone cannot rule out a delayed upload. Before sending the
same package again, check the iDRAC Job Queue, Lifecycle Log and installed
version. Start the update for that server individually and confirm the
retry only if the package is neither staged nor installed. A bulk request
will skip that package on that server. Deleting the local record does not
remove this requirement. Each confirmation covers a single upload attempt.

For a stuck job, open the server's **Jobs** tab and verify the owner and
purpose of the job. **Delete** in the live queue requests removal of that
one job on iDRAC and may cancel a pending operation. The manager rechecks
its state before deletion and refreshes the list. If iDRAC refuses, check
the job directly in iDRAC before trying again.

## Build from source

```bash
git clone https://github.com/traktuner/dell-infra-manager.git
cd dell-infra-manager
docker build -t dell-infra-manager .
```

Set `DELL_INFRA_MANAGER_SERVER_PORT` to override the HTTP listen port.
The legacy `SERVER_PORT` variable is accepted when it contains a numeric port,
so a Kubernetes Service link such as `SERVER_PORT=tcp://…` is ignored.

For development:

```bash
cd backend  && go run .                      # backend on :8080
cd frontend && npm install && npm run dev    # Vite dev on :5173, proxies to :8080
```
