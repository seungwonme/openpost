import { describe, expect, it } from 'vitest';
import { page, userEvent } from 'vitest/browser';
import { render } from 'vitest-browser-svelte';
import type { components } from '$lib/api/types';
import { analyticsMetricLabel } from '$lib/analytics-metric-label';
import { getLocale, setLocale } from '$lib/paraglide/runtime';
import AnalyticsImportedPosts from './analytics-imported-posts.svelte';
import '../../routes/layout.css';

type Item = components['schemas']['ImportedContent'];
type Summary = components['schemas']['ImportedOverview'];

function post(index: number): Item {
	return {
		id: 'post-' + index,
		account_id: 'account',
		username: 'Channel',
		platform: 'youtube',
		title: 'Native post ' + index,
		excerpt: 'The full caption',
		published_at: '2026-10-01T12:00:00Z',
		status: 'pending',
		metrics: {},
		metric_metadata: {}
	};
}

const measured: Item = {
	...post(1),
	status: 'ok',
	collected_at: '2026-10-02T12:00:00Z',
	external_url: 'https://www.youtube.com/watch?v=example',
	visibility: { metric: 'views', basis: 'video_views', value: 0 },
	metrics: {
		views: 0,
		average_view_percentage: 1245,
		estimated_revenue_usd_micros: 1,
		average_view_duration: 1250
	},
	metric_metadata: {
		views: { unit: 'count', aggregation: 'lifetime_total' },
		average_view_percentage: { unit: 'basis_points', aggregation: 'reporting_period_average' },
		estimated_revenue_usd_micros: { unit: 'usd_micros', aggregation: 'reporting_period_total' },
		average_view_duration: { unit: 'milliseconds', aggregation: 'reporting_period_average' }
	}
};

const imported: Summary = {
	total: 2,
	measured: 1,
	visibility: { value: 0, measured: 1 },
	engagement: { value: 0, measured: 0 },
	items: [measured, post(2)]
};

describe('Imported analytics', () => {
	for (const width of [1280, 390, 320])
		for (const dark of [false, true]) {
			it(`shows measurements and keyboard details at ${width}px in ${dark ? 'dark' : 'light'} mode`, async () => {
				await page.viewport(width, 1000);
				document.documentElement.classList.toggle('dark', dark);
				const screen = render(AnalyticsImportedPosts, {
					imported: {
						...imported,
						items: [
							{ ...measured, username: 'long'.repeat(25), excerpt: 'body'.repeat(100) },
							post(2)
						]
					}
				});
				try {
					await expect.element(screen.getByText(/1 of 2 posts measured/)).toBeVisible();
					const section = screen.getByRole('region', { name: 'Imported posts' }).element();
					const rows = section.querySelectorAll('article');
					expect(rows).toHaveLength(2);
					const values = (row: Element) =>
						[...row.querySelectorAll('dd')].map((v) => v.textContent?.trim());
					expect(values(section.querySelector('dl')!)).toEqual([
						'2',
						'0',
						'1 measured',
						'-',
						'0 measured'
					]);
					expect(values(rows[0])).toEqual(['0', '-']);
					expect(values(rows[1])).toEqual(['-', '-']);
					expect(rows[0].textContent).toContain('YouTube');
					expect(rows[0].querySelector('time')?.dateTime).toBe(measured.published_at);

					const toggle = screen.getByRole('button', { name: /Native post 1/ });
					const toggleButton = toggle.element();
					if (!(toggleButton instanceof HTMLButtonElement)) throw new Error('Expected a button');
					toggleButton.focus();
					await userEvent.keyboard('{Enter}');
					await expect.element(toggle).toHaveAttribute('aria-expanded', 'true');
					await expect.element(screen.getByText('12.45%')).toBeVisible();
					await expect.element(screen.getByText(/USD\s*0\.000001/)).toBeVisible();
					await expect.element(screen.getByText(/1\.25\s*sec/)).toBeVisible();
					await expect.element(screen.getByText(/Collected/)).toBeVisible();
					const link = screen.getByRole('link', { name: 'Open post on platform' });
					await expect.element(link).toHaveAttribute('href', measured.external_url!);
					await expect.element(link).toHaveAttribute('rel', 'noopener noreferrer');
					expect(section.scrollWidth).toBeLessThanOrEqual(width);
					expect(section.getBoundingClientRect().right).toBeLessThanOrEqual(width);
					if (matchMedia('(pointer: coarse)').matches || width <= 390) {
						for (const control of section.querySelectorAll('button,a')) {
							expect(control.getBoundingClientRect().height).toBeGreaterThanOrEqual(44);
						}
					}
					await screen.getByRole('button', { name: /Native post 2/ }).click();
					await expect.element(toggle).toHaveAttribute('aria-expanded', 'false');
					await expect.element(screen.getByText('Pending')).toBeVisible();
				} finally {
					await screen.unmount();
					document.documentElement.classList.remove('dark');
				}
			});
		}

	it('describes the imported scope and measured percentage in Korean', async () => {
		const locale = getLocale();
		await setLocale('ko', { reload: false });
		const screen = render(AnalyticsImportedPosts, { imported });
		try {
			await expect.element(screen.getByRole('region', { name: '가져온 게시물' })).toBeVisible();
			await expect.element(screen.getByText(/OpenPost 외부에서 발행한 게시물/)).toBeVisible();
			await expect.element(screen.getByText(/게시물 2건 중 1건/)).toBeVisible();
			await screen.getByRole('button', { name: /자세히 보기 Native post 1/ }).click();
			await expect.element(screen.getByText(/평균 시청 비율/)).toBeVisible();
			await expect.element(screen.getByText('12.45%')).toBeVisible();
			await expect.element(screen.getByText(/예상 수익/)).toBeVisible();
			expect(analyticsMetricLabel('skip_rate')).toBe('건너뛰기 비율');
			expect(analyticsMetricLabel('profile_visits')).toBe('프로필 방문 수');
			expect(analyticsMetricLabel('follows')).toBe('새 팔로우 수');
			expect(analyticsMetricLabel('report_story_replies')).toBe('스토리 답장 수');
			expect(analyticsMetricLabel('report_reposts')).toBe(analyticsMetricLabel('reposts'));
		} finally {
			await screen.unmount();
			await setLocale(locale, { reload: false });
		}
	});

	it('keeps server totals and the visible page across background refreshes', async () => {
		const items = Array.from({ length: 11 }, (_, index) => post(index + 1));
		const selection = {
			...imported,
			total: 501,
			measured: 0,
			visibility: { value: 0, measured: 0 },
			items
		};
		const screen = render(AnalyticsImportedPosts, { imported: selection });
		await expect.element(screen.getByText('Showing 10 of 501 results')).toBeVisible();
		expect(document.querySelectorAll('article')).toHaveLength(10);
		const more = screen.getByRole('button', { name: 'Load more' });
		const moreButton = more.element();
		if (!(moreButton instanceof HTMLButtonElement)) throw new Error('Expected a button');
		moreButton.focus();
		await userEvent.keyboard('{Enter}');
		await expect.element(screen.getByText('Native post 11')).toBeVisible();
		await expect.element(screen.getByRole('button', { name: /Native post 11/ })).toHaveFocus();
		await expect.element(screen.getByText('Showing 11 of 501 results')).toBeVisible();
		await expect.element(screen.getByText(/Narrow the date range/)).toBeVisible();
		await screen.rerender({ imported: { ...selection, total: 11 } });
		await expect.element(screen.getByText('Showing 11 of 11 results')).toBeVisible();
		await screen.unmount();
	});

	it('keeps unavailable posts with their caption and rejects unsafe source URLs', async () => {
		const urls = [
			'http://example.com',
			'javascript:alert(1)',
			'//example.com',
			'https://user@example.com',
			'https:///example.com',
			'https://bad host'
		];
		const items = urls.map((external_url, i) => ({
			...post(i),
			title: '',
			excerpt: 'Caption ' + i,
			status: 'unavailable',
			external_url
		}));
		const screen = render(AnalyticsImportedPosts, {
			imported: {
				...imported,
				items,
				total: items.length,
				measured: 0,
				visibility: { value: 0, measured: 0 }
			}
		});
		for (const item of items) {
			await screen.getByRole('button', { name: 'View details ' + item.excerpt }).click();
			await expect.element(screen.getByText('Unavailable')).toBeVisible();
			expect(document.querySelector('a')).toBeNull();
		}
		await screen.unmount();
	});

	it('offers account settings when no imports match', async () => {
		const screen = render(AnalyticsImportedPosts, { imported: undefined });
		await expect.element(screen.getByText('No imported posts match this selection.')).toBeVisible();
		await expect
			.element(screen.getByRole('link', { name: 'Manage social accounts' }))
			.toHaveAttribute('href', '/settings?tab=accounts');
		await screen.unmount();
	});
});
