import { m } from '$lib/paraglide/messages';

export function analyticsMetricLabel(key: string): string {
	switch (key.replace(/^report_/, '')) {
		case 'visibility':
			return m.analytics_visibility();
		case 'views':
			return m.analytics_views();
		case 'impressions':
			return m.analytics_impressions();
		case 'reach':
			return m.analytics_reach();
		case 'likes':
			return m.analytics_likes();
		case 'reactions':
			return m.analytics_reactions();
		case 'engagements':
			return m.analytics_engagements();
		case 'comments':
			return m.analytics_comments();
		case 'reposts':
			return m.analytics_reposts();
		case 'quotes':
			return m.analytics_quotes();
		case 'shares':
			return m.analytics_shares();
		case 'saves':
			return m.analytics_saves();
		case 'clicks':
			return m.analytics_clicks();
		case 'pin_clicks':
			return m.analytics_pin_clicks();
		case 'outbound_clicks':
			return m.analytics_outbound_clicks();
		case 'click_rate':
			return m.analytics_click_rate();
		case 'video_views':
			return m.analytics_video_views();
		case 'estimated_watch_time':
			return m.analytics_watch_time();
		case 'average_view_duration':
			return m.analytics_average_view_duration();
		case 'average_view_percentage':
			return m.analytics_average_view_percentage();
		case 'subscribers_gained':
			return m.analytics_subscribers_gained();
		case 'subscribers_lost':
			return m.analytics_subscribers_lost();
		case 'skip_rate':
			return m.analytics_skip_rate();
		case 'profile_visits':
			return m.analytics_profile_visits();
		case 'follows':
			return m.analytics_follows();
		case 'profile_views':
			return m.analytics_profile_views();
		case 'story_replies':
			return m.analytics_story_replies();
		case 'replies':
			return m.analytics_replies();
		case 'accounts_engaged':
			return m.analytics_accounts_engaged();
		case 'total_interactions':
			return m.analytics_total_interactions();
		case 'estimated_revenue_usd_micros':
			return m.analytics_estimated_revenue();
		case 'estimated_ad_revenue_usd_micros':
			return m.analytics_estimated_ad_revenue();
		case 'estimated_premium_revenue_usd_micros':
			return m.analytics_estimated_premium_revenue();
		case 'gross_ad_revenue_usd_micros':
			return m.analytics_gross_ad_revenue();
		case 'playback_based_cpm_usd_micros':
			return m.analytics_playback_based_cpm();
		case 'cpm_usd_micros':
			return m.analytics_cpm();
		case 'monetized_playbacks':
			return m.analytics_monetized_playbacks();
		case 'ad_impressions':
			return m.analytics_ad_impressions();
		default:
			return key.replace(/_usd_micros$/, '').replaceAll('_', ' ');
	}
}
