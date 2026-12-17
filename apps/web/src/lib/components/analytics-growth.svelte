<script lang="ts">
	import type { components } from '$lib/api/types';
	import AnalyticsGrowthPost, {
		growthWindows,
		signedChange,
		sourceLink
	} from '$lib/components/analytics-growth-post.svelte';
	import SectionHeading from '$lib/components/section-heading.svelte';
	import { getLocaleTag } from '$lib/i18n';
	import { m } from '$lib/paraglide/messages';
	import { ThemeIcon } from '$lib/themes/icons';
	import { formatSocialAccountLabel } from '$lib/utils';

	let {
		growth,
		total,
		scope,
		formatDateTime
	}: {
		growth: components['schemas']['GrowthSummary'];
		total: number;
		scope: string;
		formatDateTime: (value: string) => string;
	} = $props();

	const id = $props.id();
	const windows = $derived(growthWindows());
	const hasComparisons = $derived(windows.some(({ key }) => growth[key].measured > 0));
	const rising = $derived(
		(growth.rising ?? []).filter(
			(post) => Number.isFinite(post.views_per_hour) && post.views_per_hour > 0
		)
	);
	const timestamps = $derived([
		{ key: 'last', label: m.analytics_growth_last(), date: growth.last_collected_at },
		{ key: 'next', label: m.analytics_growth_next(), date: growth.next_sync_at }
	]);
</script>

<section
	class="min-w-0 space-y-3 [overflow-wrap:anywhere]"
	data-testid="analytics-growth"
	aria-labelledby="{id}-title"
>
	<div class="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1">
		<SectionHeading id="{id}-title" level={2} size="section">
			{m.analytics_growth_change()}
			<span class="ml-1 text-sm font-normal text-muted-foreground">{scope}</span>
		</SectionHeading>
		<dl class="flex flex-wrap gap-x-4 gap-y-1 text-xs" aria-live="polite">
			{#each timestamps as stamp (stamp.key)}
				<div class="flex flex-wrap gap-x-1" data-testid="analytics-growth-{stamp.key}">
					<dt class="text-muted-foreground">{stamp.label}</dt>
					<dd class="tabular-nums">
						{#if stamp.date && Number.isFinite(Date.parse(stamp.date))}
							<time datetime={stamp.date} data-testid="analytics-{stamp.key}-sync">
								{formatDateTime(stamp.date)}
							</time>
						{:else}
							-
						{/if}
					</dd>
				</div>
			{/each}
		</dl>
	</div>
	<dl
		class="grid min-w-0 grid-cols-3 divide-x divide-border rounded-xl border border-border bg-card text-card-foreground"
	>
		{#each windows as window (window.key)}
			{@const metric = growth[window.key]}
			<div class="min-w-0 px-2 py-3 sm:px-4" data-testid="analytics-growth-{window.key}">
				<dt class="text-xs text-muted-foreground">{window.label}</dt>
				<dd class="my-1 text-base font-semibold tabular-nums sm:text-xl">
					{metric.measured > 0 ? signedChange(metric.value) : '-'}
				</dd>
				<dd class="text-xs text-muted-foreground tabular-nums">
					{m.analytics_growth_coverage({
						measured: metric.measured.toLocaleString(getLocaleTag()),
						total: total.toLocaleString(getLocaleTag())
					})}
				</dd>
			</div>
		{/each}
	</dl>
	{#if !hasComparisons}
		<p class="text-sm text-muted-foreground" data-testid="analytics-growth-empty">
			{m.analytics_growth_empty()}
		</p>
	{:else if rising.length}
		<div class="space-y-1" data-testid="analytics-growth-rising">
			<div class="flex flex-wrap items-baseline gap-x-3 gap-y-1">
				<SectionHeading level={3} size="section">{m.analytics_growth_rising()}</SectionHeading>
				<p class="text-xs text-muted-foreground">{m.analytics_growth_basis()}</p>
			</div>
			<ol class="divide-y divide-border">
				{#each rising as post (post.id)}
					{@const link = sourceLink(post.external_url)}
					{@const title = post.title || m.analytics_untitled_publication()}
					<li
						class="grid min-w-0 gap-2 py-2 sm:grid-cols-[minmax(0,1fr)_minmax(0,1.2fr)] sm:items-center sm:gap-4"
					>
						{#snippet identity()}
							<span class="flex min-w-0 items-center gap-1">
								<span class="line-clamp-2 text-sm font-medium">{title}</span>
								{#if link}
									<ThemeIcon role="external-link" class="size-3.5 shrink-0 text-muted-foreground" />
								{/if}
							</span>
							<span class="text-xs text-muted-foreground">
								{formatSocialAccountLabel(post.username, post.platform)}
							</span>
						{/snippet}
						{#if link}
							<a
								href={link}
								class="flex min-h-11 min-w-0 flex-col justify-center rounded-sm hover:underline focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
								target="_blank"
								rel="noopener noreferrer"
							>
								{@render identity()}
							</a>
						{:else}
							<div class="min-w-0">{@render identity()}</div>
						{/if}
						<AnalyticsGrowthPost growth={post} compact />
					</li>
				{/each}
			</ol>
		</div>
	{/if}
</section>
