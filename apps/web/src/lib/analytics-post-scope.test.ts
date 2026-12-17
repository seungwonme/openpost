import { describe, expect, it } from 'vitest';

import type { components } from './api/types';
import { analyticsPostSummary } from './analytics-post-scope';

type Overview = components['schemas']['Overview'];

function overview(items: components['schemas']['ImportedOverview']['items'] = null): Overview {
	return {
		generated_at: '2026-11-20T12:00:00Z',
		range_days: 30,
		account_growth_scope: 'account_wide',
		accounts: [],
		follower_series: [],
		trends: { followers: [], engagement: [], views: [], visibility: [] },
		publications: [],
		publication_total: 3,
		content: [],
		content_total: 8,
		content_next_cursor: 'more',
		visibility_breakdown: [],
		performance: [],
		highlights: [],
		takeaways: [],
		insights: [],
		summary: {
			visibility: { value: 180, measured: 7, delta: 15 },
			engagement: { value: 30, measured: 6, delta: -4 },
			followers: { value: 2300, measured: 4, delta: -9 },
			views: { value: 150, measured: 5 },
			impressions: { value: 70, measured: 4 },
			reach: { value: 100, measured: 3 },
			follower_scope: 'account_wide',
			published: 8
		},
		imported: {
			total: 710,
			measured: 606,
			visibility: { value: 2000, measured: 530, delta: 8 },
			engagement: { value: 140, measured: 601, delta: 12 },
			items
		}
	};
}

describe('analyticsPostSummary', () => {
	it('combines full-range metrics even when the managed page is empty and imports are capped', () => {
		const items = Array.from({ length: 500 }, (_, index) => ({
			account_id: 'account-1',
			id: String(index),
			platform: 'threads',
			username: 'writer',
			title: '',
			excerpt: '',
			published_at: '2026-11-18T12:00:00Z',
			status: 'ok',
			metrics: { views: 1 },
			metric_metadata: {}
		}));
		const data = overview(items);
		const result = analyticsPostSummary(data);
		expect(result).toEqual({
			total: 718,
			managed: 8,
			imported: 710,
			visibility: { value: 2180, measured: 537 },
			engagement: { value: 170, measured: 607 },
			followers: { value: 2300, measured: 4, delta: -9 }
		});
		expect(analyticsPostSummary(data, 'all')).toEqual(result);
		expect(data.summary.visibility.delta).toBe(15);
		expect(data.imported?.engagement.delta).toBe(12);
	});

	it('uses destination counts for managed posts and keeps both source counts', () => {
		expect(analyticsPostSummary(overview(), 'managed')).toEqual({
			total: 8,
			managed: 8,
			imported: 710,
			visibility: { value: 180, measured: 7, delta: 15 },
			engagement: { value: 30, measured: 6, delta: -4 },
			followers: { value: 2300, measured: 4, delta: -9 }
		});
	});

	it('uses imported metrics alone and retains the account-wide follower change', () => {
		expect(analyticsPostSummary(overview(), 'imported')).toEqual({
			total: 710,
			managed: 8,
			imported: 710,
			visibility: { value: 2000, measured: 530, delta: 8 },
			engagement: { value: 140, measured: 601, delta: 12 },
			followers: { value: 2300, measured: 4, delta: -9 }
		});
	});

	it('keeps a reported zero distinct from a missing measurement', () => {
		const data = overview();
		data.summary.visibility = { value: 0, measured: 0 };
		data.summary.engagement = { value: 0, measured: 0 };
		data.imported = {
			total: 4,
			measured: 2,
			visibility: { value: 0, measured: 2 },
			engagement: { value: 0, measured: 0 },
			items: []
		};
		expect(analyticsPostSummary(data)).toMatchObject({
			total: 12,
			visibility: { value: 0, measured: 2 },
			engagement: { value: 0, measured: 0 }
		});
	});

	it('shows the imported coverage even before any OpenPost publication', () => {
		const data = overview();
		data.content_total = 0;
		data.publication_total = 0;
		data.summary.published = 0;
		data.summary.visibility = { value: 0, measured: 0 };
		data.summary.engagement = { value: 0, measured: 0 };
		expect(analyticsPostSummary(data)).toMatchObject({
			total: 710,
			managed: 0,
			imported: 710,
			visibility: { value: 2000, measured: 530 },
			engagement: { value: 140, measured: 601 }
		});
		expect(analyticsPostSummary(data, 'managed')?.total).toBe(0);
	});

	it('drops the previous workspace while loading and handles a workspace without imports', () => {
		expect(analyticsPostSummary(overview())?.total).toBe(718);
		expect(analyticsPostSummary(null)).toBeNull();
		expect(analyticsPostSummary(undefined, 'imported')).toBeNull();

		const next = overview();
		delete next.imported;
		next.content_total = 2;
		next.publication_total = 1;
		next.summary.published = 2;
		next.summary.visibility = { value: 44, measured: 1 };
		next.summary.engagement = { value: 3, measured: 2 };
		next.summary.followers = { value: 85, measured: 1, delta: 0 };
		expect(analyticsPostSummary(next)).toEqual({
			total: 2,
			managed: 2,
			imported: 0,
			visibility: { value: 44, measured: 1 },
			engagement: { value: 3, measured: 2 },
			followers: { value: 85, measured: 1, delta: 0 }
		});
		expect(analyticsPostSummary(next, 'imported')).toEqual({
			total: 0,
			managed: 2,
			imported: 0,
			visibility: { value: 0, measured: 0 },
			engagement: { value: 0, measured: 0 },
			followers: { value: 85, measured: 1, delta: 0 }
		});
	});
});
