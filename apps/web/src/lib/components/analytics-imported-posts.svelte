<script lang="ts">
	import { tick } from 'svelte';
	import type { components } from '$lib/api/types';
	import { analyticsMetricLabel } from '$lib/analytics-metric-label';
	import EmptyState from '$lib/components/empty-state.svelte';
	import SectionHeading from '$lib/components/section-heading.svelte';
	import { Button } from '$lib/components/ui/button';
	import { getLocaleTag } from '$lib/i18n';
	import { m } from '$lib/paraglide/messages';
	import { workspaceCtx } from '$lib/stores/workspace.svelte';
	import { ThemeIcon } from '$lib/themes/icons';
	import { formatSocialAccountLabel } from '$lib/utils';

	type Overview = components['schemas']['ImportedOverview'];
	type Metadata = components['schemas']['AnalyticsMetricMetadata'];
	let { imported }: { imported?: Overview | null } = $props();

	const id = $props.id();
	const pageSize = 10;
	let limit = $state(pageSize);
	let expanded = $state('');
	const items = $derived(imported?.items ?? []);
	const shown = $derived(items.slice(0, limit));

	async function loadMore(event: MouseEvent) {
		const firstNew = shown.length;
		limit += pageSize;
		if (event.detail === 0) {
			await tick();
			document.getElementById(id + '-toggle-' + firstNew)?.focus();
		}
	}

	function sourceLink(url?: string) {
		if (!url || !/^https:\/\/[^/]/i.test(url) || /[\s\\]/.test(url)) return;
		try {
			const parsed = new URL(url);
			if (parsed.hostname && !parsed.username && !parsed.password) return parsed.href;
		} catch {
			return;
		}
	}

	function date(value: string, withTime = false) {
		if (!Number.isFinite(Date.parse(value))) return '-';
		return new Intl.DateTimeFormat(getLocaleTag(), {
			dateStyle: 'medium',
			timeStyle: withTime ? 'short' : undefined,
			timeZone: workspaceCtx.settings.timezone || 'UTC'
		}).format(new Date(value));
	}

	function metricValue(value?: number, unit?: Metadata['unit']) {
		if (value === undefined || !Number.isFinite(value)) return '-';
		const locale = getLocaleTag();
		switch (unit) {
			case 'usd_micros':
				return new Intl.NumberFormat(locale, {
					style: 'currency',
					currency: 'USD',
					currencyDisplay: 'code',
					maximumFractionDigits: 6
				}).format(value / 1_000_000);
			case 'basis_points':
				return new Intl.NumberFormat(locale, {
					style: 'percent',
					maximumFractionDigits: 2
				}).format(value / 10_000);
			case 'milliseconds':
				return new Intl.NumberFormat(locale, {
					style: 'unit',
					unit: 'second',
					maximumFractionDigits: 3
				}).format(value / 1000);
			default:
				return value.toLocaleString(locale);
		}
	}

	function metricLabel(key: string, metadata?: Metadata) {
		const metric = analyticsMetricLabel(key);
		return metadata?.aggregation.startsWith('reporting_period_')
			? m.analytics_reporting_period_metric({ metric })
			: metric;
	}

	function collectionStatus(status: string) {
		switch (status) {
			case 'permission_required':
				return m.analytics_permission_required();
			case 'rate_limited':
				return m.analytics_rate_limited();
			case 'failed':
				return m.analytics_collection_failed();
			case 'unsupported':
				return m.analytics_unsupported();
			case 'unavailable':
				return m.analytics_evidence_unavailable();
			case 'pending':
				return m.analytics_evidence_pending();
			default:
				return '';
		}
	}
</script>

<section
	class="min-w-0 space-y-3 [overflow-wrap:anywhere]"
	aria-labelledby="{id}-heading"
	data-testid="analytics-imported-posts"
>
	<div class="space-y-1">
		<SectionHeading id="{id}-heading" level={2} size="section">
			{m.account_imports_heading()}
		</SectionHeading>
		<p class="text-sm text-muted-foreground">{m.analytics_imported_scope()}</p>
	</div>
	{#if !imported?.total}
		<EmptyState
			themeIconRole="analytics"
			title={m.analytics_imported_empty()}
			size="sm"
			headingLevel={3}
			actionLabel={m.settings_manage_accounts()}
			actionHref="/settings?tab=accounts"
		/>
	{:else}
		<dl class="grid grid-cols-3 gap-3 text-xs text-muted-foreground">
			<div>
				<dt>{m.analytics_distinct_posts()}</dt>
				<dd class="mt-1 text-lg font-semibold text-foreground tabular-nums">
					{metricValue(imported.total)}
				</dd>
			</div>
			{#each [imported.visibility, imported.engagement] as summary, i (i)}
				<div>
					<dt>{i === 0 ? m.analytics_visibility() : m.analytics_summary_engagement()}</dt>
					<dd class="mt-1 text-lg font-semibold text-foreground tabular-nums">
						{metricValue(summary.measured ? summary.value : undefined)}
					</dd>
					<dd>{m.analytics_measured_count({ count: summary.measured })}</dd>
				</div>
			{/each}
		</dl>
		<p class="text-xs text-muted-foreground">
			{m.analytics_imported_coverage({ measured: imported.measured, total: imported.total })}
		</p>
		<div class="divide-y divide-border rounded-xl border border-border">
			{#each shown as item, index (item.id)}
				{@const title = item.title || item.excerpt || m.analytics_untitled_publication()}
				{@const open = expanded === item.id}
				{@const panel = id + '-details-' + index}
				<article class="min-w-0 p-3">
					<div
						class="grid min-w-0 grid-cols-[minmax(0,1fr)_auto] items-center gap-2 sm:grid-cols-[minmax(0,1fr)_minmax(0,0.7fr)_auto]"
					>
						<div class="min-w-0">
							<h3 class="text-sm font-medium" class:line-clamp-2={!open}>{title}</h3>
							<p class="mt-1 flex flex-wrap gap-x-3 text-xs text-muted-foreground">
								<span>{formatSocialAccountLabel(item.username, item.platform)}</span>
								<time datetime={item.published_at}>{date(item.published_at)}</time>
							</p>
						</div>
						<dl
							class="col-span-2 grid grid-cols-2 gap-2 text-xs sm:col-span-1 sm:col-start-2 sm:row-start-1"
						>
							<div>
								<dt class="text-muted-foreground">{m.analytics_visibility()}</dt>
								<dd class="mt-1 text-sm font-medium tabular-nums">
									{metricValue(item.visibility?.value)}
								</dd>
							</div>
							<div>
								<dt class="text-muted-foreground">{m.analytics_summary_engagement()}</dt>
								<dd class="mt-1 text-sm font-medium tabular-nums">
									{metricValue(item.engagement)}
								</dd>
							</div>
						</dl>
						<Button
							id="{id}-toggle-{index}"
							variant="ghost"
							size="icon"
							class="col-start-2 row-start-1 sm:col-start-3"
							aria-label={m.activity_view_details() + ' ' + title}
							aria-controls={panel}
							aria-expanded={open}
							onclick={() => (expanded = open ? '' : item.id)}
						>
							<ThemeIcon role="chevron-down" class={open ? 'size-4 rotate-180' : 'size-4'} />
						</Button>
					</div>
					<div id={panel} hidden={!open} class="mt-3 space-y-3 border-t border-border pt-3">
						{#if open}
							{@const link = sourceLink(item.external_url)}
							{@const metrics = Object.entries(item.metrics)}
							{@const status = collectionStatus(item.status)}
							{#if item.title && item.excerpt && item.excerpt !== item.title}
								<p class="text-sm whitespace-pre-line">{item.excerpt}</p>
							{/if}
							{#if metrics.length}
								<dl class="grid grid-cols-2 gap-3 text-xs sm:grid-cols-3 lg:grid-cols-4">
									{#each metrics as [key, value] (key)}
										{@const metadata = item.metric_metadata[key]}
										<div>
											<dt class="text-muted-foreground">{metricLabel(key, metadata)}</dt>
											<dd class="mt-1 text-sm font-medium tabular-nums">
												{metricValue(value, metadata?.unit)}
											</dd>
										</div>
									{/each}
								</dl>
							{/if}
							{#if status || !metrics.length}
								<p class="text-sm text-muted-foreground">
									{status || m.analytics_no_measurement()}
								</p>
							{/if}
							<div class="flex flex-wrap items-center justify-between gap-2">
								{#if item.collected_at}
									<time datetime={item.collected_at} class="text-xs text-muted-foreground">
										{m.analytics_collected_at({ date: date(item.collected_at, true) })}
									</time>
								{/if}
								{#if link}
									<Button
										href={link}
										target="_blank"
										rel="noopener noreferrer"
										variant="outline"
										size="sm"
										class="min-h-11 md:min-h-9"
										multiline
									>
										{m.analytics_open_native()}
									</Button>
								{/if}
							</div>
						{/if}
					</div>
				</article>
			{/each}
		</div>
		{#if imported.total > pageSize || imported.total > items.length}
			<div class="flex flex-wrap items-center justify-between gap-2">
				<p class="text-xs text-muted-foreground" aria-live="polite">
					{m.analytics_results_range({ shown: shown.length, total: imported.total })}
				</p>
				{#if shown.length < items.length}
					<Button size="sm" variant="outline" onclick={loadMore}>
						{m.account_imports_load_more()}
					</Button>
				{:else if imported.total > items.length}
					<p class="text-xs text-muted-foreground">{m.analytics_imported_limit()}</p>
				{/if}
			</div>
		{/if}
	{/if}
</section>
