import type {
	Server,
	ServerCache,
	Dashboard,
	ThermalInfo,
	PowerInfo,
	FirmwareComponent,
	AvailableUpdate,
	Job,
	IDRACJob,
	StorageDetail,
	BiosAttributes,
	BiosRegistryEntry,
	VirtualMedia,
	LogEntry,
	ResetType
} from './types';

const BASE = '/api/v1';

class RetryRequired extends Error {
	previousJob: string;

	constructor(message: string, previousJob: string) {
		super(message);
		this.previousJob = previousJob;
	}
}

// Only a session challenge should navigate. iDRAC/VNC and the trusted
// proxy can also return 401. Never replay a mutation after signing in.
export async function sessionFetch(path: string, init?: RequestInit): Promise<Response> {
	const res = await fetch(path, init);
	if (res.status === 401 && res.headers.get('WWW-Authenticate') === 'OIDC') {
		window.location.replace('/login?expired=1');
	}
	return res;
}

async function request<T>(method: string, path: string, body?: unknown): Promise<T> {
	const res = await sessionFetch(BASE + path, {
		method,
		headers: body ? { 'Content-Type': 'application/json' } : {},
		body: body ? JSON.stringify(body) : undefined
	});
	if (!res.ok) {
		const err = await res.json().catch(() => ({ error: res.statusText }));
		if (res.status === 409 && typeof err.retry_of === 'string' && err.retry_of) {
			throw new RetryRequired(err.error, err.retry_of);
		}
		throw new Error(err.error ?? res.statusText);
	}
	if (res.status === 204) return undefined as T;
	return res.json();
}

// Servers
export const api = {
	servers: {
		list: () => request<Server[]>('GET', '/servers'),
		get: (id: string) => request<Server>('GET', `/servers/${id}`),
		create: (data: unknown) => request<Server>('POST', '/servers', data),
		update: (id: string, data: unknown) => request<Server>('PUT', `/servers/${id}`, data),
		delete: (id: string) => request<void>('DELETE', `/servers/${id}`),
		// Stateless: tests credentials in body, nothing persisted to DB.
		testCredentials: (data: unknown) =>
			request<{ ok: boolean; error?: string }>('POST', '/servers/test', data),
		// For an existing server: tests with stored credentials.
		test: (id: string) => request<{ ok: boolean; error?: string }>('POST', `/servers/${id}/test`)
	},
	cache: {
		summary: (id: string) => request<ServerCache>('GET', `/servers/${id}/summary`),
		thermal: (id: string) => request<ThermalInfo>('GET', `/servers/${id}/thermal`),
		power: (id: string) => request<PowerInfo>('GET', `/servers/${id}/power`),
		storage: (id: string) => request<StorageDetail[]>('GET', `/servers/${id}/storage`),
		firmware: (id: string) => request<FirmwareComponent[]>('GET', `/servers/${id}/firmware`)
	},
	power: {
		action: (id: string, action: ResetType) =>
			request<{ ok: boolean }>('POST', `/servers/${id}/power`, { action }),
		bulk: (serverIds: string[], action: ResetType) =>
			request<unknown[]>('POST', '/servers/bulk/power', { server_ids: serverIds, action })
	},
	bios: {
		get: (id: string) => request<BiosAttributes>('GET', `/servers/${id}/bios`),
		registry: (id: string) =>
			request<{ RegistryEntries: { Attributes: BiosRegistryEntry[] } }>('GET', `/servers/${id}/bios/registry`),
		patch: (id: string, attributes: Record<string, unknown>, applyTime = 'OnReset') =>
			request<{ job_id: string }>('PATCH', `/servers/${id}/bios/settings`, {
				attributes,
				apply_time: applyTime
			}),
		pending: (id: string) => request<Job[]>('GET', `/servers/${id}/bios/pending`)
	},
	virtualmedia: {
		status: (id: string) => request<VirtualMedia[]>('GET', `/servers/${id}/virtualmedia`),
		insert: (id: string, imageUrl: string, slot = 'CD') =>
			request<{ ok: boolean }>('POST', `/servers/${id}/virtualmedia/insert`, {
				image_url: imageUrl,
				slot
			}),
		eject: (id: string, slot = 'CD') =>
			request<{ ok: boolean }>('POST', `/servers/${id}/virtualmedia/eject`, { slot })
	},
	firmware: {
		inventory: (id: string) => request<FirmwareComponent[]>('GET', `/servers/${id}/firmware`),
		// `refresh=true` does a conditional GET against Dell's catalog server
		// before running the comparison — cheap if Dell hasn't published a
		// newer catalog (304), full re-download otherwise.
		available: (id: string, refresh = false) =>
			request<AvailableUpdate[]>(
				'GET',
				`/servers/${id}/firmware/available${refresh ? '?refresh=1' : ''}`
			),
		update: async (id: string, update: AvailableUpdate, confirmRetry: (warning: string) => boolean) => {
			const submit = (previousJob?: string) => request<{ job_id: string }>('POST', `/servers/${id}/firmware/update`, {
				confirm_retry_of: previousJob,
				component: update.component,
				inventory_id: update.inventory_id,
				software_id: update.software_id,
				catalog_path: update.catalog_path,
				version: update.available_version,
				apply_time: 'OnReset'
			});
			try {
				return await submit();
			} catch (error) {
				if (!(error instanceof RetryRequired)) throw error;
				if (!confirmRetry(error.message)) return null;
				return submit(error.previousJob);
			}
		},
		bulkUpdate: (serverIds: string[], component: string, catalogPath: string, version: string) =>
			request<{ server_id: string; ok: boolean; error?: string }[]>('POST', '/servers/bulk/firmware/update', {
				server_ids: serverIds,
				component,
				catalog_path: catalogPath,
				version,
				apply_time: 'OnReset'
			})
	},
	catalog: {
		info: () =>
			request<{
				available: boolean;
				date_time?: string;
				version?: string;
				fetched_at?: string;
			}>('GET', '/catalog/info'),
		refresh: () =>
			request<{
				updated: boolean;
				date_time?: string;
				version?: string;
				fetched_at?: string;
			}>('POST', '/catalog/refresh')
	},
	jobs: {
		all: () => request<Job[]>('GET', '/jobs'),
		forServer: (id: string) => request<Job[]>('GET', `/servers/${id}/jobs`),
		idrac: (id: string) => request<IDRACJob[]>('GET', `/servers/${id}/jobs/idrac`),
		deleteLive: async (serverId: string, job: IDRACJob, confirmDelete: () => boolean) => {
			if (!job.Id || job.Id === '.' || job.Id === '..') throw new Error('Invalid iDRAC job ID.');
			if (!confirmDelete()) return;
			await request<void>('DELETE', `/servers/${serverId}/jobs/idrac/${encodeURIComponent(job.Id)}`, {
				confirm_delete: true, state: job.JobState
			});
		},
		delete: (serverId: string, jobId: string) =>
			request<void>('DELETE', `/servers/${serverId}/jobs/${jobId}`),
		dismiss: (serverId: string, jobId: string) =>
			request<void>('POST', `/servers/${serverId}/jobs/${jobId}/dismiss`, { confirm_local_only: true }),
		clearAll: (serverId: string) => request<{ ok: boolean }>('DELETE', `/servers/${serverId}/jobs`)
	},
	eventlog: {
		get: (id: string, top = 100, skip = 0) =>
			request<{ Members: LogEntry[]; 'Members@odata.count': number }>(
				'GET',
				`/servers/${id}/eventlog?top=${top}&skip=${skip}`
			),
		clear: (id: string) => request<{ ok: boolean }>('DELETE', `/servers/${id}/eventlog`)
	},
	console: {
		hostKey: (id: string) => request<SSHHostKeyChange>('GET', `/servers/${id}/console/host-key`),
		forgetHostKey: (id: string, change: SSHHostKeyChange) =>
			request<void>('DELETE', `/servers/${id}/console/host-key`, change)
	},
	vnc: {
		/** Idempotent: returns port + token, configures iDRAC only if needed. */
		enable: (id: string) =>
			request<{ port: number; token: string; fallback?: string; error?: string }>(
				'POST',
				`/servers/${id}/vnc/enable`
			),
		/** Clears stored credentials so next enable rotates the iDRAC password. */
		reset: (id: string) => request<{ ok: boolean }>('POST', `/servers/${id}/vnc/reset`),
		/** Builds the WebSocket URL for the VNC proxy (not a fetch call). */
		proxyUrl: (id: string): string => {
			const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
			return `${proto}//${location.host}/api/v1/servers/${id}/vnc/proxy`;
		}
	},
	dashboard: () => request<Dashboard>('GET', '/dashboard'),
	auth: {
		me: () =>
			request<{
				user: { email: string; name?: string; groups?: string[] };
				auth_enabled: boolean;
				oidc: boolean;
			}>('GET', '/me')
	},
	settings: {
		getNotifications: () => request<NotificationSettings>('GET', '/settings/notifications'),
		updateNotifications: (data: NotificationSettingsInput) =>
			request<{ ok: boolean }>('PUT', '/settings/notifications', data),
		testNotifications: (data: NotificationSettingsInput) =>
			request<{ ok: boolean }>('POST', '/settings/notifications/test', data),
		/** Triggers the firmware-update digest immediately, ignoring the daily
		 *  schedule. Useful for verifying SMTP setup without waiting until
		 *  tomorrow morning. Sends only if there are outdated components. */
		sendDigestNow: () =>
			request<{ ok: boolean }>('POST', '/settings/notifications/digest-now')
	},
	appliance: {
		updateStatus: () => request<ApplianceUpdateStatus>('GET', '/appliance/update'),
		applyUpdate: () => request<{ updated: boolean; version: string; binary_sha256?: string }>('POST', '/appliance/update')
	}
};

export type ApplianceUpdateStatus = {
	supported: boolean;
	current_version: string;
	current_commit: string;
	current_sha256: string;
	repository: string;
	latest_version?: string;
	release_url?: string;
	update_available?: boolean;
	checked_at?: string;
	check_error?: string;
	active_firmware_jobs?: number;
};

export type NotificationSettings = {
	enabled: boolean;
	smtp_host: string;
	smtp_port: number;
	smtp_username: string;
	smtp_from: string;
	smtp_tls: 'none' | 'starttls' | 'tls';
	recipients: string;
	on_server_offline: boolean;
	on_health_critical: boolean;
	on_job_failed: boolean;
	on_firmware_updates: boolean;
	updated_at: string;
	has_password: boolean;
};

export type NotificationSettingsInput = Omit<NotificationSettings, 'updated_at' | 'has_password'> & {
	smtp_password?: string;
};

export type SSHHostKeyChange = {
	old_fingerprint: string;
	new_fingerprint: string;
};
