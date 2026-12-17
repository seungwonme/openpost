<script lang="ts" module>
	import { getLocaleTag } from '$lib/i18n';
	import { m } from '$lib/paraglide/messages';

	export function sourceLink(url?: string) {
		if (!url || !/^https:\/\/[^/]/i.test(url) || /[\s\\]/.test(url)) return;
		try {
			const parsed = new URL(url);
			if (parsed.hostname && !parsed.username && !parsed.password) return parsed.href;
		} catch {
			return;
		}
	}

	export function growthWindows() {
		return [
			{ key: 'hour', label: m.analytics_growth_hours({ count: 1 }) },
			{ key: 'day', label: m.analytics_growth_hours({ count: 24 }) },
			{ key: 'week', label: m.analytics_range_days({ days: 7 }) }
		] as const;
	}

	export function signedChange(value?: number) {
		return value != null && Number.isFinite(value)
			? value.toLocaleString(getLocaleTag(), { signDisplay: 'exceptZero' })
			: '-';
	}
</script>

<script lang="ts">
	import type { components } from '$lib/api/types';
	import { analyticsMetricLabel } from '$lib/analytics-metric-label';

	let {
		growth,
		compact = false
	}: {
		growth: components['schemas']['PostGrowth'];
		compact?: boolean;
	} = $props();
	const metric = $derived(analyticsMetricLabel(growth.visibility_metric));
	const windows = $derived(growthWindows());
	const milestones = $derived([
		{ hours: 1, value: growth.first_hour },
		{ hours: 6, value: growth.first_six_hours },
		{ hours: 24, value: growth.first_day }
	]);
	const hasChanges = $derived(windows.some(({ key }) => Number.isFinite(growth[key])));
	const hasMilestones = $derived(milestones.some(({ value }) => Number.isFinite(value)));
</script>

<div
	class={[
		'min-w-0 text-xs [overflow-wrap:anywhere]',
		compact
			? 'grid items-center gap-1 lg:grid-cols-[minmax(0,1fr)_minmax(0,1.7fr)] lg:gap-3'
			: 'space-y-2'
	]}
	data-testid="analytics-growth-post"
>
	{#if growth.views_per_hour != null && Number.isFinite(growth.views_per_hour)}
		<p class="text-sm font-semibold tabular-nums">
			{m.analytics_growth_speed({
				metric,
				value: growth.views_per_hour.toLocaleString(getLocaleTag(), {
					signDisplay: 'exceptZero',
					maximumSignificantDigits: 4
				})
			})}
		</p>
	{/if}
	{#if !compact && hasChanges}
		<div>
			<p class="text-muted-foreground">{m.analytics_growth_change()}</p>
			<dl class="mt-1 flex flex-wrap gap-x-4 gap-y-1">
				{#each windows as window (window.key)}
					<div class="flex flex-wrap gap-x-1">
						<dt class="text-muted-foreground">{window.label}</dt>
						<dd class="font-medium tabular-nums">{signedChange(growth[window.key])}</dd>
					</div>
				{/each}
			</dl>
		</div>
	{/if}
	{#if hasMilestones}
		<div data-testid="analytics-growth-milestones">
			<p class="text-muted-foreground">{m.analytics_growth_milestones({ metric })}</p>
			<dl class="mt-1 flex flex-wrap gap-x-4 gap-y-1">
				{#each milestones as point (point.hours)}
					<div class="flex flex-wrap gap-x-1">
						<dt class="text-muted-foreground">
							{m.analytics_growth_hours({ count: point.hours })}
						</dt>
						<dd class="font-medium tabular-nums">
							{point.value != null && Number.isFinite(point.value)
								? point.value.toLocaleString(getLocaleTag())
								: '-'}
						</dd>
					</div>
				{/each}
			</dl>
		</div>
	{/if}
</div>
