# dell-infra-manager

Self-hosted Dell PowerEdge / iDRAC9 management tool. Replaces Dell OpenManage
Enterprise for homelab and small-business setups — single static Go binary,
embedded SvelteKit UI, talks Redfish straight to iDRAC.

**Access is open by default.** Anyone who can reach the manager can control
servers. Restrict network access and [configure authentication](#web-access)
before exposing it to users.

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

## Web access

Choose one mode. Without authentication settings the manager stays open.
For a trusted authentication proxy, use `AUTH_ENABLED=true`. The proxy must
strip incoming identity headers, set `X-Auth-Request-Email` and be the only
route to the application. Override the header names with `AUTH_USER_HEADER`,
`AUTH_NAME_HEADER` and `AUTH_GROUP_HEADER` if needed.

### Keycloak single sign-on

Everyone admitted has full administrative access, including power, firmware,
KVM and SSH host key management. Use a dedicated group. Example environment
(replace all example values with your own):

```dotenv
AUTH_METHODS=oidc
PUBLIC_URL=https://manager.example.org
OIDC_ISSUER=https://id.example.org/realms/home
OIDC_CLIENT_ID=dell-infra-manager
OIDC_CLIENT_SECRET_FILE=/run/secrets/manager-oidc/client-secret
OIDC_AUTHZ=claims
OIDC_ALLOWED_GROUPS=/infrastructure/idrac-admins
OIDC_BUTTON_LABEL=Sign in with Keycloak
OIDC_AUTO_REDIRECT=true
```

Only the last two settings are optional. The defaults are `Sign in with
single sign-on` and `false`. Automatic sign-in pauses after sign-out or
a failed login. Keep `PUBLIC_URL` at the HTTPS origin without a path. Mount
the secret as a read-only file. OIDC is configured through the environment
only. Proxy authentication must be off. Missing required settings, unknown
`AUTH_*`, `OIDC_*` or `WEB_SESSION_*` variables, empty group lists and failed
issuer discovery prevent startup. Removing **all** authentication settings
opens the app.

1. In Keycloak create an OpenID Connect client. Enable client authentication
   and Standard flow, require PKCE with S256 and leave other grants off.
   Keep refresh tokens enabled and the default `profile` and `email` scopes.
2. Set the exact valid redirect URI to
   `https://manager.example.org/api/auth/oidc/callback` and the valid post
   logout redirect URI to `https://manager.example.org/login?signed_out=1`.
   Use your public origin for both. Avoid wildcards.
3. In the dedicated client scope add a **Group Membership** mapper with
   token claim name `groups`, **Full group path** and **Add to ID token** on.
   Assign the intended administrators. The comma-separated allow-list must
   match at least one signed group. A full path matches exactly. A bare
   `admins` matches `admins` or `/admins` only, never `/other/admins`.
4. Terminate HTTPS at a trusted ingress. Preserve Host, Origin and WebSocket
   upgrades. Omit callback query strings from access logs. For Kubernetes
   use one replica, disable service links if they inject reserved variables,
   mount a Secret and keep `/healthz` for probes. For internal routing map
   the public issuer hostname to the internal ingress Service IP with
   `hostAliases`. Allow HTTPS egress to that listener (the destination pod
   and target port after DNAT). Preserve the issuer URL and TLS validation.

Only `GET /healthz`, `GET /login`, the login start at `GET /api/auth/oidc/login`,
its callback and same-origin `POST /api/auth/logout` work without a session.
Use the same HTTPS origin for WebSockets and writes. The app logs attempted
operations with the user and stable subject. It omits callback query strings.

The browser holds the ten-minute login state, nonce and PKCE verifier in a
Secure, HttpOnly, SameSite=Lax cookie sealed with AES-256-GCM. The server
keeps one counter per expiry minute and marks consumed attempts in a bitmap
until that minute ends. Abandoned starts reserve no login slots. Session
and refresh data stay in process memory. A restart signs everyone out and
invalidates outstanding login cookies.

The app verifies group membership at sign-in, immediately with a refresh
grant and again every five minutes during use, including open WebSockets.
A refused grant, invalid identity or missing group ends the session immediately.
For network errors, timeouts and HTTP 5xx, an existing session keeps its last
verified access for up to five minutes from the scheduled check. Open sockets
retry after 15 seconds, other requests retry on next use after that delay.
Only a successful check resets the grace period. New sign-ins always require
a successful check.

Sessions expire after one hour without HTTP activity or twelve hours total.
Even with `OIDC_AUTO_REDIRECT=true`, an expired tab requires a click to sign
in again. **Sign out** also works after local expiry. It clears the local
cookies and opens Keycloak logout. Confirm there to end the Keycloak session.

## iDRAC connection security

Enable **Verify TLS Certificate** for each iDRAC that presents a certificate
trusted by the appliance and matching the configured hostname. The option
remains off by default for existing and factory-configured iDRAC certificates.

The SSH console stores the host key fingerprint and key type on first contact.
Make the first connection on a trusted network. SSH refuses a different key
before sending the iDRAC password. With OIDC or proxy authentication enabled, open
**Check SSH host key** after the SSH console disconnects to see the saved and
current fingerprints. Verify the current fingerprint directly on your iDRAC,
then select **Forget old key and trust verified key** to replace the saved key
and reconnect.

With authentication disabled, the web console cannot inspect or replace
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
