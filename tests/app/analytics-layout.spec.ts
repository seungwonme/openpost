import { randomUUID } from "node:crypto";
import { expect, test, type APIRequestContext, type Page } from "@playwright/test";
import builtins from "../../apps/server/internal/services/themes/builtins.v1.json" with { type: "json" };
import { authenticatePage, createWorkspace, registerUser } from "./helpers";

const platforms = ["x", "threads", "bluesky", "mastodon", "linkedin"];

function growthFixture(sparse: boolean, updated: boolean) {
  const missing = { value: 0, measured: 0 };
  if (sparse) {
    const empty = { hour: missing, day: missing, week: missing, rising: [] };
    return { all: empty, managed: empty, imported: empty };
  }
  const managed = {
    hour: { value: 0, measured: 4 },
    day: { value: -12, measured: 7 },
    week: missing,
    rising: [],
    last_collected_at: updated ? "2026-09-05T12:16:00Z" : "2026-09-05T11:55:00Z",
    next_sync_at: updated ? "2026-09-05T12:31:00Z" : "2026-09-05T12:15:00Z",
  };
  const imported = {
    hour: { value: updated ? 1527 : 1407, measured: 5 },
    day: { value: 9024, measured: 17 },
    week: { value: 56983, measured: 15 },
    last_collected_at: updated ? "2026-09-05T12:23:00Z" : "2026-09-05T12:00:00Z",
    next_sync_at: updated ? "2026-09-05T12:38:00Z" : "2026-09-05T12:45:00Z",
    rising: [
      {
        id: "external-sample",
        platform: "youtube",
        username: "paperstudio",
        title: "Mixing watercolor pigments",
        visibility_metric: "views",
        views_per_hour: 68,
        hour: 68,
        day: 218,
        first_hour: 0,
        first_six_hours: 137,
        first_day: 218,
      },
    ],
  };
  return {
    managed,
    imported,
    all: {
      ...imported,
      hour: { value: updated ? 1527 : 1407, measured: 9 },
      day: { value: 9012, measured: 24 },
      next_sync_at: managed.next_sync_at,
    },
  };
}

async function openSourceSummary(
  page: Page,
  request: APIRequestContext,
  scheme: "light" | "dark",
  sparse = false,
) {
  const { token } = await registerUser(request, `analytics-source-${randomUUID()}@example.com`);
  const workspace = await createWorkspace(request, token, "Studio reports");
  await authenticatePage(page, token);
  const account = { id: "sample-channel", platform: "youtube", username: "paperstudio" };
  const reads: string[] = [];
  const refreshes: unknown[] = [];
  let updated = false;
  let queuedReads = 0;
  const errors: string[] = [];
  page.on("pageerror", (error) => errors.push(error.message));
  const family = builtins.find((theme) => theme.id === "dither")!;
  await page.route("**/api/v1/themes/resolved?**", (route) =>
    route.fulfill({
      json: {
        id: family.id,
        revision: family.revision,
        name: family.name,
        iconPack: family.iconPack,
        source: "builtin",
        requestedScheme: scheme,
        scheme,
        // SAFETY: The Dither fixture includes both color schemes.
        manifest: family.schemes[scheme as keyof typeof family.schemes],
        fonts: [],
        assets: [],
      },
    }),
  );
  await page.route("**/api/v1/accounts?**", (route) =>
    route.fulfill({
      json: [
        {
          id: account.id,
          platform: account.platform,
          workspace_id: workspace.id,
          account_username: account.username,
          is_active: true,
        },
      ],
    }),
  );
  await page.route("**/api/v1/account-features?**", (route) =>
    route.fulfill({
      json: [{ social_account_id: account.id, feature: "analytics", effective_enabled: true }],
    }),
  );
  await page.route("**/api/v1/analytics/refresh", (route) => {
    reads.push("refresh");
    refreshes.push(route.request().postDataJSON());
    return route.fulfill({ json: { queued: 2 } });
  });
  const sample = {
    account_id: account.id,
    platform: account.platform,
    username: account.username,
    published_at: "2026-09-04T12:00:00Z",
    collected_at: "2026-09-05T12:00:00Z",
    status: "ok",
    metrics: sparse ? {} : { views: 218, likes: 9 },
    metric_metadata: {},
  };
  await page.route("**/api/v1/analytics?**", (route) => {
    reads.push(route.request().url());
    const queued = refreshes.length > 0 && !updated;
    if (queued) queuedReads++;
    return route.fulfill({
      json: {
        range_days: 30,
        pending_syncs: queued ? 2 : 0,
        growth: growthFixture(sparse, updated),
        // A publication may have several destinations. The two samples below
        // deliberately represent only a fraction of the aggregate populations.
        publication_total: 11,
        content_total: 14,
        summary: {
          followers: { value: 4321, measured: 1 },
          visibility: { value: sparse ? 0 : 34567, measured: 14 },
          engagement: { value: sparse ? 0 : 321, measured: sparse ? 0 : 14 },
          views: { value: sparse ? 0 : 34567, measured: 14 },
          impressions: { value: 0, measured: 0 },
          reach: { value: 0, measured: 0 },
          published: 14,
        },
        accounts: [
          {
            ...account,
            account_supported: true,
            content_supported: true,
            status: "ok",
            last_synced_at: sample.collected_at,
            metrics: { followers: 4321 },
          },
        ],
        content: [
          {
            ...sample,
            title: "Binding a sketchbook",
            reference: { type: "openpost", publication_id: "sample", rendition_id: "video" },
            metric_availability: "available",
            measurements: {},
          },
        ],
        imported: {
          total: 37,
          measured: 29,
          visibility: { value: sparse ? 0 : 1200000, measured: sparse ? 0 : 29 },
          engagement: { value: sparse ? 0 : 9555, measured: 29 },
          items: [{ ...sample, id: "external-sample", title: "Mixing watercolor pigments" }],
        },
        trends: { followers: [], engagement: [], views: [], visibility: [] },
        insights: [],
      },
    });
  });
  await page.goto(`/analytics?workspace=${workspace.id}`);
  await expect(page.getByTestId("analytics-scope-all")).toHaveAttribute("aria-pressed", "true");
  await expect(page.locator("html")).toHaveAttribute("data-theme-scheme", scheme);
  await page.evaluate(() => document.fonts.ready);
  return {
    reads,
    errors,
    workspaceID: workspace.id,
    refreshes,
    queuedReads: () => queuedReads,
    finishRefresh() {
      updated = true;
    },
  };
}

async function expectSourceTotals(
  page: Page,
  selected: "all" | "managed" | "imported",
  visibility: string | null,
  engagement: string | null,
  posts: string,
) {
  for (const scope of ["all", "managed", "imported"]) {
    const control = page.getByTestId(`analytics-scope-${scope}`);
    await expect(control).toHaveAttribute("aria-pressed", String(scope === selected));
    await expect(control).toBeInViewport();
  }
  const totals = { visibility, engagement, followers: "4,321", posts };
  for (const [key, value] of Object.entries(totals)) {
    const tile = page.getByTestId(`analytics-tile-${key}`);
    if (value === null) {
      await expect(tile.getByRole("img", { name: /^[\d,]+$/ })).toHaveCount(0);
      await expect(tile.getByText("-", { exact: true })).toBeVisible();
    } else {
      await expect(tile.getByRole("img", { name: value, exact: true })).toBeVisible();
    }
    expect(await tile.evaluate((el) => el.scrollWidth <= el.clientWidth + 1)).toBe(true);
  }
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
}

async function expectPostGrowth(page: Page, scope: "all" | "managed" | "imported") {
  const growth = page.getByTestId("analytics-growth");
  await expect(growth).toBeVisible();
  await expect(page.getByTestId("analytics-last-sync")).toHaveAttribute(
    "datetime",
    scope === "managed" ? "2026-09-05T11:55:00Z" : "2026-09-05T12:00:00Z",
  );
  await expect(page.getByTestId("analytics-next-sync")).toHaveAttribute(
    "datetime",
    scope === "imported" ? "2026-09-05T12:45:00Z" : "2026-09-05T12:15:00Z",
  );
  const hour = page.getByTestId("analytics-growth-hour");
  const day = page.getByTestId("analytics-growth-day");
  const week = page.getByTestId("analytics-growth-week");
  const rising = page.getByTestId("analytics-growth-rising");
  const coverage = { all: "9/51", managed: "4/14", imported: "5/37" };
  await expect(hour).toContainText(`${coverage[scope]} measured`);
  if (scope === "managed") {
    await expect(hour.getByText("0", { exact: true })).toBeVisible();
    await expect(day).toContainText("-12");
    await expect(week.getByText("-", { exact: true })).toBeVisible();
    await expect(rising).toHaveCount(0);
  } else {
    await expect(hour).toContainText("+1,407");
    await expect(day).toContainText(scope === "all" ? "+9,012" : "+9,024");
    await expect(week).toContainText("+56,983");
    await expect(rising).toContainText("Mixing watercolor pigments");
    await expect(rising).toContainText("+68/h");
    const milestones = rising.getByTestId("analytics-growth-milestones");
    await expect(milestones.locator("dd")).toHaveText(["0", "137", "218"]);
  }
  expect(await growth.evaluate((el) => el.scrollWidth <= el.clientWidth + 1)).toBe(true);
}

for (const scheme of ["light", "dark"] as const) {
  for (const width of [1280, 390, 320]) {
    test.describe(`analytics summary ${scheme} ${width}`, () => {
      test.use({
        colorScheme: scheme,
        contextOptions: { reducedMotion: "reduce" },
        hasTouch: width < 768,
        locale: "en-US",
        viewport: { width, height: 900 },
      });
      test("post source totals use all matching posts without reloading", async ({
        page,
        request,
      }, testInfo) => {
        const { reads, errors } = await openSourceSummary(page, request, scheme);
        await expectSourceTotals(page, "all", "1,234,567", "9,876", "51");
        await expectPostGrowth(page, "all");
        const initialReads = [...reads];
        const controls = await page.getByTestId(/^analytics-scope-/).evaluateAll((buttons) =>
          buttons.map((button) => {
            const { top, height } = button.getBoundingClientRect();
            return { top, height };
          }),
        );
        expect(controls).toHaveLength(3);
        expect(new Set(controls.map((item) => item.top)).size).toBe(1);
        if (width < 768) expect(controls.every((item) => item.height >= 44)).toBe(true);
        await page.screenshot({ path: testInfo.outputPath("scope.png") });

        const managed = page.getByTestId("analytics-scope-managed");
        await managed.focus();
        await managed.press("Enter");
        await expect(managed).toBeFocused();
        await expectSourceTotals(page, "managed", "34,567", "321", "14");
        await expectPostGrowth(page, "managed");

        const imported = page.getByTestId("analytics-scope-imported");
        await imported.focus();
        await imported.press("Space");
        await expect(imported).toBeFocused();
        await expectSourceTotals(page, "imported", "1,200,000", "9,555", "37");
        await expectPostGrowth(page, "imported");
        await expect(page.getByLabel("Sort content", { exact: true })).toBeVisible();
        await expect(page.getByTestId("analytics-imported-posts")).toBeVisible();
        await expect(page.getByTestId("analytics-export")).toHaveCount(0);
        await page.screenshot({ path: testInfo.outputPath("scope-imported.png") });
        await page.getByTestId("analytics-scope-all").click();
        await expectSourceTotals(page, "all", "1,234,567", "9,876", "51");
        await expectPostGrowth(page, "all");
        await page
          .getByTestId("analytics-growth")
          .screenshot({ path: testInfo.outputPath("growth.png") });
        expect(reads).toEqual(initialReads);
        expect(errors).toEqual([]);
      });
    });
  }
}

test("post source totals distinguish measured zero from missing", async ({ page, request }) => {
  await page.emulateMedia({ reducedMotion: "reduce" });
  const { reads, errors } = await openSourceSummary(page, request, "light", true);
  await expectSourceTotals(page, "all", "0", "0", "51");
  await expect(page.getByTestId("analytics-growth-empty")).toBeVisible();
  await expect(page.getByTestId("analytics-growth-milestones")).toHaveCount(0);
  await expect(page.getByTestId("analytics-last-sync")).toHaveCount(0);
  await expect(page.getByTestId("analytics-next-sync")).toHaveCount(0);
  const initialReads = [...reads];
  await page.getByTestId("analytics-scope-managed").click();
  await expectSourceTotals(page, "managed", "0", null, "14");
  await page.getByTestId("analytics-scope-imported").click();
  await expectSourceTotals(page, "imported", null, "0", "37");
  expect(reads).toEqual(initialReads);
  expect(errors).toEqual([]);
});

test("post growth refresh keeps the last reading while workspace jobs are queued", async ({
  page,
  request,
}, testInfo) => {
  await page.setViewportSize({ width: 390, height: 900 });
  await page.emulateMedia({ colorScheme: "light", reducedMotion: "reduce" });
  const fixture = await openSourceSummary(page, request, "light");
  await page.getByTestId("analytics-scope-imported").click();
  await expectPostGrowth(page, "imported");
  const refresh = page.getByTestId("analytics-refresh");
  await expect(refresh).toHaveAccessibleName("Refresh workspace");
  await refresh.focus();
  await page.keyboard.press("Enter");
  await expect.poll(fixture.queuedReads).toBeGreaterThan(0);
  await expect(page.getByText("Workspace updates queued (2).", { exact: true })).toBeVisible();
  await expect(refresh).toHaveAttribute("aria-busy", "true");
  await expect(refresh).toBeFocused();
  await expectPostGrowth(page, "imported");
  await page.keyboard.press("Space");
  await page.screenshot({ path: testInfo.outputPath("growth-queued.png") });

  // The mutation acknowledges the queue. Only a later overview contains new observations.
  fixture.finishRefresh();
  await expect(page.getByTestId("analytics-last-sync")).toHaveAttribute(
    "datetime",
    "2026-09-05T12:23:00Z",
    { timeout: 12_000 },
  );
  await expect(page.getByTestId("analytics-next-sync")).toHaveAttribute(
    "datetime",
    "2026-09-05T12:38:00Z",
  );
  await expect(page.getByTestId("analytics-growth-hour")).toContainText("+1,527");
  await expect(page.getByTestId("analytics-scope-imported")).toHaveAttribute(
    "aria-pressed",
    "true",
  );
  await expect(refresh).toHaveAttribute("aria-busy", "false");
  await expect(refresh).toBeFocused();
  expect(fixture.refreshes).toEqual([{ workspace_id: fixture.workspaceID }]);
  expect(fixture.errors).toEqual([]);
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
});

test("native repurpose restores its authorized Workspace before resolving the source", async ({
  page,
  request,
}) => {
  const { token } = await registerUser(request, `analytics-handoff-${randomUUID()}@example.com`);
  const first = await createWorkspace(request, token, "Browser workspace");
  const target = await createWorkspace(request, token, "Native workspace");
  await authenticatePage(page, token);
  await page.addInitScript((workspace) => {
    localStorage.setItem("openpost_current_workspace", JSON.stringify(workspace));
  }, first);
  const reads: string[] = [];
  await page.route("**/api/v1/account-features?**", (route) => route.fulfill({ json: [] }));
  await page.route("**/api/v1/analytics?**", (route) => {
    reads.push(new URL(route.request().url()).searchParams.get("workspace_id") ?? "");
    return route.fulfill({
      json: {
        range_days: 30,
        publication_total: 0,
        content_total: 0,
        accounts: [],
        content: [],
        publications: [],
        insights: [],
        takeaways: [],
        performance: [],
        highlights: [],
        visibility_breakdown: [],
        follower_series: [],
        trends: { followers: [], engagement: [], views: [], visibility: [] },
        summary: {
          followers: { value: 0, measured: 0 },
          engagement: { value: 0, measured: 0 },
          views: { value: 0, measured: 0 },
          visibility: { value: 0, measured: 0 },
          impressions: { value: 0, measured: 0 },
          reach: { value: 0, measured: 0 },
          published: 0,
        },
      },
    });
  });
  let resolved: Record<string, unknown> | undefined;
  await page.route("**/api/v1/analytics/repurpose", (route) => {
    resolved = route.request().postDataJSON();
    return route.fulfill({ status: 422, json: { detail: "Source fixture reached" } });
  });
  const source = { type: "openpost", publication_id: randomUUID(), rendition_id: randomUUID() };
  const query = new URLSearchParams({
    workspace: target.id,
    repurpose_type: source.type,
    repurpose_publication_id: source.publication_id,
    repurpose_rendition_id: source.rendition_id,
    days: "30",
  });
  await page.goto(`/analytics?${query}`);
  await expect
    .poll(() => resolved, { timeout: 15_000 })
    .toEqual({
      workspace_id: target.id,
      reference: source,
      range: { days: 30 },
    });
  expect(reads).toContain(target.id);
  expect(page.url()).not.toContain("repurpose_type");
});
const content = platforms.map((platform, index) => ({
  reference: {
    type: "openpost",
    publication_id: `publication-${index}`,
    rendition_id: `rendition-${index}`,
  },
  source: "openpost",
  platform,
  account_id: `account-${index}`,
  username: "@rodrgds",
  title: [
    "A long post with enough detail to wrap across many lines. ".repeat(12),
    "This felt SOOOO good.",
    "Approval prompts FEEL safe because they ask a human.",
    "Looking clean ay?",
    "Lately, I'm more surprised when GitHub works than when it doesn't",
  ][index],
  published_at: "2026-09-04T12:00:00Z",
  status: "ok",
  metric_availability: "available",
  metrics: { likes: 8 - index, views: 1200 },
  measurements: {},
  engagement: 8 - index,
}));
const trend = Array.from({ length: 30 }, (_, index) => ({
  date: new Date(Date.UTC(2026, 7, 8 + index)).toISOString().slice(0, 10),
  value: 10 + index,
  items: [
    {
      key: `post-${index}`,
      label: content[index % 5].title,
      platform: platforms[index % 5],
      value: 10 + index,
    },
  ],
}));

for (const scheme of ["light", "dark"] as const) {
  for (const width of [1280, 390, 320]) {
    test.describe(`account filter ${scheme} ${width}`, () => {
      test.use({ colorScheme: scheme, hasTouch: width < 768 });
      test("account filter keeps reset reachable after selecting the last account", async ({
        page,
        request,
      }, testInfo) => {
        const { token } = await registerUser(
          request,
          `analytics-filter-${randomUUID()}@example.com`,
        );
        const workspace = await createWorkspace(request, token, "Analytics filter");
        await authenticatePage(page, token);
        await page.setViewportSize({ width, height: 600 });
        await page.emulateMedia({ colorScheme: scheme, reducedMotion: "reduce" });
        const errors: string[] = [];
        page.on("pageerror", (error) => errors.push(error.message));
        const requests: string[] = [];
        await page.route("**/api/v1/account-features?**", (route) => route.fulfill({ json: [] }));
        await page.route("**/api/v1/analytics?**", (route) => {
          requests.push(new URL(route.request().url()).searchParams.get("account_ids") ?? "all");
          return route.fulfill({
            json: {
              range_days: 30,
              content_total: 0,
              summary: {
                followers: { value: 0, measured: 0 },
                engagement: { value: 0, measured: 0 },
                views: { value: 0, measured: 0 },
                impressions: { value: 774, measured: 16 },
                reach: { value: 0, measured: 0 },
                published: 0,
              },
              accounts: Array.from({ length: 9 }, (_, index) => ({
                id: `account-${index}`,
                platform: platforms[index % platforms.length],
                username: `account${index}`,
                status: "ok",
                account_supported: true,
                content_supported: true,
                metrics: {},
              })),
              content: [],
              trends: {},
              insights: [],
            },
          });
        });
        await page.route("**/api/v1/social-sets?**", (route) =>
          route.fulfill({
            json: [
              {
                id: "historical-set",
                workspace_id: workspace.id,
                name: "Historical set",
                is_default: false,
                accounts: [
                  { social_account_id: "inactive-account", platform: "linkedin", display_order: 0 },
                ],
                created_at: "2026-09-01T00:00:00Z",
                updated_at: "2026-09-01T00:00:00Z",
              },
            ],
          }),
        );
        await page.goto(`/analytics?workspace=${workspace.id}`);
        const filter = page.getByRole("button", { name: /^Account filter/ });
        await filter.click();
        const menu = page
          .locator('[data-slot="popover-content"]')
          .filter({ hasText: "Account filter" });
        await menu.getByRole("searchbox").fill("account8");
        await menu.getByRole("checkbox", { name: /account8/ }).click();
        await expect.poll(() => requests.at(-1)).toBe("account-8");
        await menu.getByRole("searchbox").fill("account2");
        await menu.getByRole("checkbox", { name: /account2/ }).click();
        await expect.poll(() => requests.at(-1)).toBe("account-2,account-8");
        await expect(filter).toContainText("2 accounts");
        await expect(page.getByText(/^Impressions/)).toHaveCount(0);
        const reset = menu.getByRole("checkbox", { name: "All accounts", exact: true });
        await expect(reset).toBeInViewport();
        if (width < 768)
          expect((await reset.locator("..").boundingBox())!.height).toBeGreaterThanOrEqual(44);
        expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(
          true,
        );
        await page.screenshot({ path: testInfo.outputPath("account-reset-menu.png") });
        await reset.click();
        await expect(filter).toContainText("All accounts");
        await page.keyboard.press("Escape");
        await expect(filter).toBeFocused();
        await page.getByRole("button", { name: /^Reporting window:/ }).click();
        await page.getByRole("button", { name: "7 days", exact: true }).click();
        await expect.poll(() => requests.at(-1)).toBe("all");
        await filter.click();
        await menu.getByRole("button", { name: "Historical set", exact: true }).click();
        await expect.poll(() => requests.at(-1)).toBe("inactive-account");
        await expect(filter).toContainText("Historical set");
        expect(errors).toEqual([]);
      });
    });
  }
}

for (const [themeID, scheme] of [
  ["dither", "light"],
  ["dither", "dark"],
  ["workshop", "light"],
  ["workshop", "dark"],
  ["studio", "light"],
  ["midnight", "dark"],
] as const) {
  for (const width of [1440, 1200, 390, 320]) {
    test.describe(`${themeID} ${scheme} ${width}`, () => {
      test.use({ colorScheme: scheme, hasTouch: width < 768 });
      test(`analytics actions remain inside their rows at ${width}px`, async ({
        page,
        request,
      }, testInfo) => {
        const { token } = await registerUser(
          request,
          `analytics-layout-${width}-${randomUUID()}@example.com`,
        );
        const workspace = await createWorkspace(request, token, "Analytics layout");
        let refreshReads = -1;
        let staleCursorRequests = 0;
        await authenticatePage(page, token);
        await page.setViewportSize({ width, height: 1000 });
        const errors: string[] = [];
        page.on("pageerror", (error) => errors.push(error.message));
        await page.route("**/api/v1/account-features?**", (route) => route.fulfill({ json: [] }));
        await page.route("**/api/v1/analytics?**", (route) => {
          const params = new URL(route.request().url()).searchParams;
          if (params.get("cursor")) {
            if (refreshReads >= 0) {
              staleCursorRequests++;
              return route.fulfill({ status: 400, json: { detail: "Cursor expired" } });
            }
            return route.fulfill({
              json: {
                content: [
                  {
                    ...content[1],
                    reference: { type: "openpost", publication_id: "older", rendition_id: "older" },
                    title: "Earlier analytics result",
                  },
                ],
              },
            });
          }
          if (refreshReads >= 0) refreshReads++;
          const hasOlder = params.get("days") === "7";
          return route.fulfill({
            json: {
              range_days: 30,
              content_total: content.length + Number(hasOlder),
              content_next_cursor: hasOlder ? "older-page" : undefined,
              publication_total: content.length,
              pending_syncs: refreshReads === 1 ? 1 : 0,
              highlights: content.slice(0, 2),
              summary: {
                followers: {
                  value:
                    refreshReads >= 2
                      ? 241
                      : new URL(route.request().url()).searchParams.get("days") === "7"
                        ? 200
                        : 100,
                  measured: 5,
                },
                engagement: { value: 30, measured: 5 },
                visibility: { value: 6000, measured: 5 },
                views: { value: 6000, measured: 5 },
                impressions: { value: 774, measured: 16 },
                reach: { value: 0, measured: 0 },
                published: 5,
              },
              accounts: platforms.map((platform, index) => ({
                id: `account-${index}`,
                platform,
                username: "@rodrgds",
                status: index === 4 ? "permission_required" : "ok",
                error_message: index === 4 ? "Reconnect LinkedIn to collect analytics." : undefined,
                last_synced_at: "2026-09-04T12:00:00Z",
                account_supported: true,
                content_supported: true,
                metrics: { followers: 20 },
              })),
              content,
              trends: { views: trend, visibility: trend, engagement: trend, followers: trend },
              insights: [
                {
                  kind: "most_engagement_actions",
                  status: "available",
                  value: 1500,
                  metric: "engagement",
                  content: content[0],
                },
                {
                  kind: "strongest_measured_destination",
                  status: "available",
                  value: 1600,
                  metric: "engagement",
                  account_id: "account-1",
                  platform: "threads",
                  username: "rodrgds",
                },
                {
                  kind: "follower_decline",
                  status: "insufficient_data",
                  reason: "incompatible_semantics",
                  value: 0,
                  metric: "followers",
                },
              ].map((insight) => ({
                ...insight,
                measured_count: 5,
                comparison_sample: 5,
                period: {
                  filter_start: "2026-09-01T00:00:00Z",
                  filter_end: "2026-09-30T00:00:00Z",
                  aggregation: "lifetime_total",
                },
              })),
            },
          });
        });
        const family = builtins.find((theme) => theme.id === themeID)!;
        await page.route("**/api/v1/themes/resolved?**", (route) =>
          route.fulfill({
            json: {
              id: family.id,
              revision: family.revision,
              name: family.name,
              iconPack: family.iconPack,
              source: "builtin",
              requestedScheme: scheme,
              scheme,
              // SAFETY: Each test case pairs a built-in family with a scheme it declares.
              manifest: family.schemes[scheme as keyof typeof family.schemes],
              fonts: [],
              assets: [],
            },
          }),
        );
        await page.emulateMedia({
          colorScheme: scheme,
          reducedMotion: width === 320 ? "reduce" : "no-preference",
        });
        await page.goto(`/analytics?workspace=${workspace.id}`);
        await expect(page.getByRole("heading", { name: "What to do next" })).toHaveCount(0);
        await expect(page.locator("summary").filter({ hasText: "Data notes" })).toHaveCount(0);
        const section = page.locator('section[aria-labelledby="analytics-content-heading"]');
        const row = page.getByTestId("analytics-content-row").first();
        await expect(row).toBeVisible();
        await page.evaluate(() => document.fonts.ready);
        await page
          .getByRole("heading", { name: "Analytics", exact: true })
          .scrollIntoViewIfNeeded();
        await page.screenshot({ path: testInfo.outputPath("overview.png") });
        // The shell owns scrolling: the document must not grow past the viewport
        // while the page content is taller than it.
        await expect
          .poll(() => page.evaluate(() => document.documentElement.scrollHeight <= innerHeight))
          .toBe(true);
        if (width >= 1200) {
          await expect(page.getByTestId("analytics-content-table-header")).toBeVisible();
        }
        expect((await row.boundingBox())!.height).toBeLessThanOrEqual(width < 768 ? 180 : 100);
        const insights = page.locator('section[aria-labelledby="analytics-insights-heading"]');
        expect((await insights.boundingBox())!.height).toBeLessThanOrEqual(width < 768 ? 650 : 330);
        await insights.screenshot({ path: testInfo.outputPath("insights.png") });
        const warning = page.getByText("Reconnect LinkedIn to collect analytics.", {
          exact: false,
        });
        await expect(warning).not.toBeVisible();
        const audience = page.locator('section[aria-labelledby="analytics-composition-heading"]');
        const highlights = page.getByRole("heading", { name: "Top posts", exact: true });
        expect((await audience.boundingBox())!.y).toBeLessThan((await highlights.boundingBox())!.y);
        const exportButton = page.getByTestId("analytics-export");
        expect((await exportButton.boundingBox())!.width).toBeLessThanOrEqual(44);
        const warnings = page.getByRole("button", { name: /Warnings/ });
        await warnings.focus();
        await warnings.press("Enter");
        await expect(warning).toBeVisible();
        await expect(
          page.getByText("Views are plays or opens reported by the platform.", { exact: false }),
        ).toBeVisible();
        await page
          .locator('[data-slot="popover-content"][aria-label="Data notes"]')
          .screenshot({ path: testInfo.outputPath("warnings.png") });
        await page.keyboard.press("Escape");
        await expect(warnings).toBeFocused();
        await expect(warning).not.toBeVisible();
        await expect(page.getByRole("img", { name: "100", exact: true })).toBeVisible();
        await page.getByRole("button", { name: /^Reporting window:/ }).click();
        await page.getByRole("button", { name: "7 days", exact: true }).click();
        await expect(page.getByRole("img", { name: "200", exact: true })).toBeVisible();
        await page.getByRole("button", { name: "Load more results" }).click();
        await expect(page.getByText("Earlier analytics result", { exact: true })).toBeVisible();
        let finishRefresh!: () => void;
        const refreshFinished = new Promise<void>((resolve) => {
          finishRefresh = resolve;
        });
        await page.route("**/api/v1/analytics/refresh", async (route) => {
          await refreshFinished;
          refreshReads = 0;
          await route.fulfill({ json: { queued: 5 } });
        });
        const refresh = page.getByTestId("analytics-refresh");
        await page.evaluate(() => document.fonts.ready);
        const refreshWidth = (await refresh.boundingBox())!.width;
        await refresh.focus();
        await refresh.press("Enter");
        await expect(refresh).toHaveAttribute("aria-busy", "true");
        await expect(refresh).toBeFocused();
        expect((await refresh.boundingBox())!.width).toBe(refreshWidth);
        await expect
          .poll(() =>
            refresh.evaluate((button) =>
              button
                .getAnimations({ subtree: true })
                .every(
                  (animation) =>
                    animation.effect?.getTiming().iterations === Infinity ||
                    animation.playState !== "running",
                ),
            ),
          )
          .toBe(true);
        await page.screenshot({ path: testInfo.outputPath("summary-refreshing.png") });
        finishRefresh();
        await expect(page.getByRole("img", { name: "241", exact: true })).toBeVisible({
          timeout: 12_000,
        });
        await expect(refresh).toHaveAttribute("aria-busy", "false");
        expect(staleCursorRequests).toBe(0);
        await expect(page.getByText("Earlier analytics result", { exact: true })).toHaveCount(0);
        await expect(refresh).toBeFocused();
        expect((await refresh.boundingBox())!.width).toBe(refreshWidth);
        await expect(page.locator("html")).toHaveAttribute("data-theme-id", themeID);
        await expect(page.locator("html")).toHaveAttribute("data-theme-scheme", scheme);
        const metrics = page.getByRole("group", { name: "Chart metric", exact: true });
        await metrics.scrollIntoViewIfNeeded();
        expect(
          await metrics.evaluate(
            (group) =>
              group.getBoundingClientRect().right <=
              group.closest("section")!.getBoundingClientRect().right,
          ),
        ).toBe(true);
        for (const metric of await metrics.getByRole("button").all()) {
          const bounds = await metric.evaluate((button) => {
            const range = document.createRange();
            range.selectNodeContents(button);
            const label = range.getBoundingClientRect();
            const control = button.getBoundingClientRect();
            return {
              leftInset: label.left - control.left,
              rightInset: control.right - label.right,
              height: control.height,
            };
          });
          expect(bounds.leftInset).toBeGreaterThanOrEqual(4);
          expect(bounds.rightInset).toBeGreaterThanOrEqual(4);
          if (width < 768) expect(bounds.height).toBeGreaterThanOrEqual(44);
        }
        const engagement = metrics.getByRole("button", { name: /^Engagement/ });
        await engagement.focus();
        await engagement.press("Enter");
        await expect(engagement).toHaveAttribute("aria-pressed", "true");
        await expect(
          page.getByRole("img", { name: "Daily engagement", exact: true }),
        ).toBeVisible();
        const views = metrics.getByRole("button", { name: /^Visibility/ });
        await views.focus();
        await views.press("Enter");
        await expect(views).toHaveAttribute("aria-pressed", "true");
        await metrics.screenshot({ path: testInfo.outputPath("metric-controls.png") });
        await page.getByRole("img", { name: "Visibility" }).scrollIntoViewIfNeeded();
        await page.screenshot({ path: testInfo.outputPath("chart.png") });
        if (themeID === "dither") {
          const figure = page.getByRole("figure", { name: "Visibility" });
          const day = figure.getByRole("button").nth(width < 768 ? 6 : 15);
          const bar = day.locator("[data-chart-fill]").first();
          const before = await bar.evaluate((el: SVGRectElement) => ({
            x: el.x.baseVal.value,
            y: el.y.baseVal.value,
            height: el.height.baseVal.value,
          }));
          await day.focus();
          await expect(day).toHaveAttribute("data-chart-active", "true");
          const tooltip = figure.getByRole("status");
          await expect(tooltip).toBeVisible();
          const bounds = (await tooltip.boundingBox())!;
          const viewport = (await figure.getByTestId("analytics-chart-scroll").boundingBox())!;
          expect(bounds.x).toBeGreaterThanOrEqual(viewport.x);
          expect(bounds.x + bounds.width).toBeLessThanOrEqual(viewport.x + viewport.width);
          expect(
            await bar.evaluate((el: SVGRectElement) => ({
              x: el.x.baseVal.value,
              y: el.y.baseVal.value,
              height: el.height.baseVal.value,
            })),
          ).toEqual(before);
          await figure.screenshot({
            path: `.impeccable/review/dither-polish/analytics-${width}-${scheme}.png`,
          });
        }
        await section
          .locator("h2")
          .evaluate((element) => element.scrollIntoView({ block: "start" }));
        await page.screenshot({ path: testInfo.outputPath("results.png") });
        for (const action of await row.getByRole("button").all()) {
          const bounds = await action.boundingBox();
          const rowBounds = await row.boundingBox();
          if (width < 768) expect(bounds!.height).toBeGreaterThanOrEqual(44);
          expect(bounds!.x).toBeGreaterThanOrEqual(rowBounds!.x);
          expect(bounds!.x + bounds!.width).toBeLessThanOrEqual(rowBounds!.x + rowBounds!.width);
        }
        const details = row.locator("button[aria-expanded]");
        await details.focus();
        await page.keyboard.press("Enter");
        await expect(details).toHaveAttribute("aria-expanded", "true");
        await expect(
          page.locator(`[id="${await details.getAttribute("aria-controls")}"]`),
        ).toBeVisible();
        await details.click();
        await expect(details).toHaveAttribute("aria-expanded", "false");
        await expect(page.getByRole("group", { name: "Content source" })).toHaveCount(0);
        expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(
          true,
        );
        expect(errors).toEqual([]);
      });
    });
  }
}

test("Developer shortcut uses the theme chevron and opens from the keyboard", async ({
  page,
  request,
}, testInfo) => {
  const { token } = await registerUser(request, `account-chevron-${randomUUID()}@example.com`);
  const workspace = await createWorkspace(request, token, "Account disclosure");
  await page.emulateMedia({ reducedMotion: "reduce" });
  await authenticatePage(page, token);
  await page.route("**/api/v1/accounts?**", (route) =>
    route.fulfill({
      json: [
        {
          id: "account-x",
          workspace_id: workspace.id,
          platform: "x",
          account_username: "rodrgds",
          account_name: "Rodrigo",
          slug: "main-x",
          disabled: false,
          created_at: "2026-09-01T12:00:00Z",
        },
      ],
    }),
  );
  await page.route("**/api/v1/account-features?**", (route) => route.fulfill({ json: [] }));
  await page.goto("/settings?tab=accounts");
  await page.getByTestId("account-card-account-x").getByRole("button").click();
  await page.getByRole("menuitem", { name: "Account details", exact: true }).click();
  const summary = page.locator("summary").filter({ hasText: "Developer shortcut" });
  await summary.scrollIntoViewIfNeeded();
  await page
    .getByTestId("account-settings-drawer")
    .screenshot({ path: testInfo.outputPath("shortcut-closed.png") });
  await expect(summary.locator('svg[data-theme-icon="chevron-down"]')).toBeVisible();
  await summary.focus();
  await page.keyboard.press("Enter");
  await expect(page.locator("#account-slug")).toBeVisible();
  await page
    .getByTestId("account-settings-drawer")
    .screenshot({ path: testInfo.outputPath("shortcut-open.png") });
  await page.keyboard.press("Enter");
  await expect(page.locator("#account-slug")).not.toBeVisible();
});
