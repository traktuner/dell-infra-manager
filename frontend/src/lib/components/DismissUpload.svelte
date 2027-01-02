<script lang="ts">
	import { api } from '$lib/api';
	import type { Job } from '$lib/types';

	let { job, onDismiss }: { job: Job; onDismiss?: () => void } = $props();
	let busy = $state(false);

	async function dismiss() {
		if (!job.outcome_unknown || busy) return;
		if (!confirm(
			'Have you checked the iDRAC queue and confirmed it is safe to resume uploads?\n\n' +
			'This marks the local job as failed and allows other packages to proceed. Sending this package again requires separate confirmation. ' +
			'It does not contact iDRAC, change its queue or cancel an update.\n\nDismiss locally?'
		)) return;
		busy = true;
		try {
			await api.jobs.dismiss(job.server_id, job.id);
			await onDismiss?.();
		} catch (e) {
			alert((e as Error).message);
		} finally {
			busy = false;
		}
	}
</script>

{#if job.outcome_unknown}
	<button
		onclick={dismiss}
		disabled={busy}
		class="my-2 min-h-11 rounded-lg bg-amber-500/10 px-3 text-sm text-amber-300 hover:bg-amber-500/20 disabled:opacity-50"
	>Dismiss locally</button>
{/if}
