<script lang="ts">
	import NumberFlow from '@number-flow/svelte';
	import { getLocaleTag } from '$lib/i18n';

	let {
		value,
		locale = getLocaleTag(),
		exact = false
	}: { value: number | null; locale?: string; exact?: boolean } = $props();
	const format = $derived<Intl.NumberFormatOptions>(
		exact
			? { notation: 'standard', maximumFractionDigits: 0 }
			: { notation: 'compact', maximumFractionDigits: 1 }
	);
	const label = $derived(value === null ? '' : new Intl.NumberFormat(locale, format).format(value));
</script>

{#if value === null}
	<span>-</span>
{:else}
	<NumberFlow
		{value}
		{format}
		locales={locale}
		role="img"
		aria-label={label}
		transformTiming={{ duration: 300, easing: 'ease-out' }}
		opacityTiming={{ duration: 150, easing: 'ease-out' }}
	/>
{/if}
