import { test } from 'node:test';
import assert from 'node:assert/strict';
import { api } from './src/lib/api.ts';

const update = { component: 'BIOS', catalog_path: 'bios.exe', available_version: '2' };

test('only explicit consent can resubmit a rejected firmware request, once', async (t) => {
	const requests = [];
	const warning = 'Check the iDRAC queue';
	t.mock.method(globalThis, 'fetch', async (url, opts) => {
		assert.equal(url, '/api/v1/servers/test/firmware/update');
		requests.push(JSON.parse(opts.body));
		return Response.json({ error: warning, retry_of: 'attempt' }, { status: 409 });
	});
	const cancel = await api.firmware.update('test', update, (message) => {
		assert.equal(message, warning);
		return false;
	});
	assert.equal(cancel, null);
	assert.equal(requests.length, 1);
	await assert.rejects(api.firmware.update('test', update, () => true), /iDRAC/);
	assert.deepEqual(requests.map((r) => r.confirm_retry_of), [undefined, undefined, 'attempt']);
	assert.ok(requests.every((r) => r.apply_time === 'OnReset'));
});

test('live job deletion uses only the selected remote resource and state', async (t) => {
	const fetch = t.mock.method(globalThis, 'fetch', async () => new Response(null, { status: 204 }));
	const job = { Id: 'JID_external', JobState: 'New' };
	await api.jobs.deleteLive('test', job, () => false);
	await assert.rejects(api.jobs.deleteLive('test', { Id: '..' }, () => true), /Invalid/);
	assert.equal(fetch.mock.callCount(), 0);
	await api.jobs.deleteLive('test', job, () => true);
	assert.equal(fetch.mock.callCount(), 1);
	const [url, opts] = fetch.mock.calls[0].arguments;
	assert.equal(url, '/api/v1/servers/test/jobs/idrac/JID_external');
	assert.equal(opts.method, 'DELETE');
	assert.deepEqual(JSON.parse(opts.body), { confirm_delete: true, state: 'New' });
});

test('only an OIDC session challenge redirects, without retrying a write', async (t) => {
	const redirects = [];
	const headers = new Headers();
	const fetch = t.mock.method(globalThis, 'fetch', async () => Response.json({ error: 'denied' }, { status: 401, headers }));
	globalThis.window = { location: { replace: (path) => redirects.push(path) } };
	t.after(() => { delete globalThis.window; });
	await assert.rejects(api.auth.me(), /denied/);
	assert.deepEqual(redirects, []);
	headers.set('WWW-Authenticate', 'OIDC');
	await assert.rejects(api.servers.delete('test'), /denied/);
	assert.deepEqual(redirects, ['/login?expired=1']);
	assert.equal(fetch.mock.callCount(), 2);
});
