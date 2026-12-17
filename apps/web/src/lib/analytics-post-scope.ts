import type { components } from './api/types';

export type AnalyticsPostScope = 'all' | 'managed' | 'imported';

type MetricSummary = components['schemas']['MetricSummary'];

function postMetric(managed?: MetricSummary, imported?: MetricSummary): MetricSummary {
	if (!managed || !imported) return managed ?? imported ?? { value: 0, measured: 0 };

	// The server does not supply a common comparison baseline across sources.
	return {
		value: managed.value + imported.value,
		measured: managed.measured + imported.measured
	};
}

export function analyticsPostSummary(
	overview: components['schemas']['Overview'] | null | undefined,
	scope: AnalyticsPostScope = 'all'
) {
	if (!overview) return null;

	// The server removes overlapping posts before summarizing the full range.
	// A paged or capped list cannot reconstruct those totals or their coverage.
	const managed = overview.content_total;
	const imported = overview.imported?.total ?? 0;
	const managedSummary = scope === 'imported' ? undefined : overview.summary;
	const importedSummary = scope === 'managed' ? undefined : overview.imported;

	return {
		visibility: postMetric(managedSummary?.visibility, importedSummary?.visibility),
		engagement: postMetric(managedSummary?.engagement, importedSummary?.engagement),
		followers: overview.summary.followers,
		total: (managedSummary ? managed : 0) + (importedSummary ? imported : 0),
		managed,
		imported
	};
}
