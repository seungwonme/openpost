import { describe, expect, it } from 'vitest';
import { render } from 'vitest-browser-svelte';
import type { components } from '$lib/api/types';
import { getLocale, setLocale } from '$lib/paraglide/runtime';
import AnalyticsGrowth from './analytics-growth.svelte';
import AnalyticsGrowthPost from './analytics-growth-post.svelte';
import AnalyticsImportedPosts from './analytics-imported-posts.svelte';
import '../../routes/layout.css';

type Growth = components['schemas']['GrowthSummary'];
type Rising = components['schemas']['GrowthPost'];
const post: Rising = {
	id: 'ranked',
	username: 'Channel',
	platform: 'youtube',
	title: 'A rising video',
	external_url: 'https://www.youtube.com/watch?v=example',
	visibility_metric: 'views',
	views_per_hour: 2.75,
	day: 66,
	first_hour: 0,
	first_day: 2048
};
const growth: Growth = {
	last_collected_at: '2026-12-01T08:03:00Z',
	next_sync_at: '2026-12-01T09:03:00Z',
	hour: { value: 0, measured: 0 },
	day: { value: 0, measured: 2 },
	week: { value: -3, measured: 1 },
	rising: [post]
};
const props = {
	growth,
	scope: 'All networks',
	total: 50,
	formatDateTime: (iso: string) => iso.slice(11, 16)
};

function values(root: Element) {
	return [...root.querySelectorAll('dd')].map((element) => element.textContent?.trim());
}

describe('Analytics growth', () => {
	it('respects coverage and replaces scope, dates and ranking together', async () => {
		const screen = render(AnalyticsGrowth, props);
		await expect.element(screen.getByText('All networks')).toBeVisible();
		expect(values(screen.getByTestId('analytics-growth-hour').element())).toEqual([
			'-',
			'0/50 measured'
		]);
		expect(values(screen.getByTestId('analytics-growth-day').element())).toEqual([
			'0',
			'2/50 measured'
		]);
		expect(values(screen.getByTestId('analytics-growth-week').element())).toEqual([
			'-3',
			'1/50 measured'
		]);
		await expect.element(screen.getByTestId('analytics-last-sync')).toHaveTextContent('08:03');
		await expect.element(screen.getByTestId('analytics-next-sync')).toHaveTextContent('09:03');
		await screen.rerender({
			...props,
			scope: 'Imported',
			total: 14,
			growth: {
				hour: { value: 1407, measured: 3 },
				day: { value: 0, measured: 0 },
				week: { value: 0, measured: 0 },
				rising: null,
				next_sync_at: 'invalid'
			}
		});
		await expect.element(screen.getByText('Imported')).toBeVisible();
		expect(values(screen.getByTestId('analytics-growth-hour').element())).toEqual([
			'+1,407',
			'3/14 measured'
		]);
		expect(document.querySelector('time')).toBeNull();
		expect(document.querySelector('ol')).toBeNull();
		await screen.unmount();
	});

	it('shows the comparison requirement when there is no baseline', async () => {
		const absent = { value: 0, measured: 0 };
		const screen = render(AnalyticsGrowth, {
			...props,
			growth: { hour: absent, day: absent, week: absent, rising: null }
		});
		await expect.element(screen.getByTestId('analytics-growth-empty')).toBeVisible();
		expect(document.querySelector('time')).toBeNull();
		expect(document.querySelector('ol')).toBeNull();
		await screen.unmount();
	});

	it('keeps positive hourly rates distinct from cumulative milestones and rejects unsafe links', async () => {
		const screen = render(AnalyticsGrowth, {
			...props,
			growth: {
				...growth,
				rising: [
					post,
					{
						...post,
						id: 'slow',
						title: 'Slow rise',
						visibility_metric: 'impressions',
						external_url: 'https://user@example.com/video',
						views_per_hour: 0.001,
						first_hour: undefined,
						first_day: undefined
					},
					{ ...post, id: 'flat', views_per_hour: 0 }
				]
			}
		});
		await expect.element(screen.getByText('Views +2.75/h')).toBeVisible();
		await expect.element(screen.getByText('Impressions +0.001/h')).toBeVisible();
		expect(document.querySelectorAll('li')).toHaveLength(2);
		await expect.element(screen.getByRole('link')).toHaveAttribute('href', post.external_url!);
		await expect.element(screen.getByRole('link')).toHaveAttribute('rel', 'noopener noreferrer');
		expect(values(screen.getByTestId('analytics-growth-milestones').element())).toEqual([
			'0',
			'-',
			'2,048'
		]);
		await screen.unmount();
	});

	it('shows a measured milestone before any rate or change is available', async () => {
		const screen = render(AnalyticsGrowthPost, {
			growth: { visibility_metric: 'views', first_six_hours: 50 }
		});
		expect(values(screen.getByTestId('analytics-growth-milestones').element())).toEqual([
			'-',
			'50',
			'-'
		]);
		expect(document.querySelectorAll('dl')).toHaveLength(1);
		expect(screen.getByTestId('analytics-growth-post').element().textContent).not.toContain('/h');
		await screen.unmount();
	});

	it('shows per-post changes and cumulative impressions in Korean imported details', async () => {
		const locale = getLocale();
		await setLocale('ko', { reload: false });
		const screen = render(AnalyticsImportedPosts, {
			imported: {
				total: 1,
				measured: 1,
				visibility: { value: 170, measured: 1 },
				engagement: { value: 0, measured: 0 },
				items: [
					{
						id: 'native',
						account_id: 'account',
						username: 'Team',
						platform: 'linkedin',
						title: '외부 게시물',
						excerpt: '',
						status: 'ok',
						published_at: '2026-11-29T08:03:00Z',
						visibility: { value: 170, metric: 'impressions', basis: 'post_displays' },
						metrics: { impressions: 170 },
						metric_metadata: {},
						growth: {
							visibility_metric: 'impressions',
							first_hour: 12,
							day: 72,
							views_per_hour: 3
						}
					}
				]
			}
		});
		try {
			await screen.getByRole('button', { name: /자세히 보기 외부 게시물/ }).click();
			await expect.element(screen.getByText('시간당 노출수 +3')).toBeVisible();
			await expect.element(screen.getByText('발행 후 누적 노출수')).toBeVisible();
			expect(values(screen.getByTestId('analytics-growth-post').element())).toEqual([
				'-',
				'+72',
				'-',
				'12',
				'-',
				'-'
			]);
		} finally {
			await screen.unmount();
			await setLocale(locale, { reload: false });
		}
	});
});
