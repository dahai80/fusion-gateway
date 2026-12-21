// Unified investigation state (Task 7) — a shared absolute window plus
// supported filters must survive navigation between Explorer and Latency.
//
// Requires a live gateway with persistence enabled and request logs covering
// both stream states inside the selected window. Skips entirely unless
// FG_BASE and FG_CONFIG point at a running disposable test instance; never
// run against production.

const { test, expect, login, adminApi, openAsAdmin } = require('../fixtures');

const RUN = Boolean(process.env.FG_BASE && process.env.FG_CONFIG);

test.describe('investigation: shared state across views', () => {
    test.skip(!RUN, 'set FG_BASE and FG_CONFIG to run the live investigation E2E');

    test('absolute window and stream=false filter survive Explorer -> Latency', async ({ page }) => {
        const { token } = await login(page);
        const api = adminApi(page, token);

        // Find a window that contains both stream and non-stream rows.
        const now = new Date();
        const from = new Date(now.getTime() - 24 * 3600 * 1000);
        const search = async (isStream) => {
            const res = await api('POST', '/insights/logs/search', {
                from: from.toISOString(), to: now.toISOString(),
                is_stream: isStream, limit: 1, offset: 0,
            });
            expect(res.status()).toBe(200);
            return (await res.json()).total || 0;
        };
        const [streamCount, nonStreamCount] = await Promise.all([search(true), search(false)]);
        test.skip(streamCount === 0 || nonStreamCount === 0, 'fixture data needs both stream states in the last 24h');

        // Open Explorer with an explicit absolute UTC window and is_stream=false.
        const params = new URLSearchParams({
            from: from.toISOString(),
            to: now.toISOString(),
            timezone: 'UTC',
            granularity: 'hour',
            population: 'all_requests',
            is_stream: 'false',
        });
        await openAsAdmin(page, token, `/admin/insights/explorer?${params.toString()}`);

        // Every visible row must be non-streaming.
        await page.waitForSelector('.ant-table-row', { timeout: 15000 });
        const streamCells = await page.locator('.ant-table-row').evaluateAll((rows) =>
            rows.map((r) => r.textContent || ''),
        );
        for (const text of streamCells) {
            expect(text.toLowerCase()).not.toContain('stream true');
        }

        // Navigate to Latency via the shared bar link.
        await page.getByRole('link', { name: 'Latency', exact: true }).click();
        await page.waitForURL('**/admin/insights/latency**');

        const url = new URL(page.url());
        expect(url.searchParams.get('from')).toBe(from.toISOString());
        expect(url.searchParams.get('to')).toBe(now.toISOString());
        expect(url.searchParams.get('is_stream')).toBe('false');
        // Latency fixes its population to generation; the shared bar keeps the
        // URL population, and the bar marks stream filters as unsupported on
        // analytical views rather than silently dropping them.
        await expect(page.getByText(/unsupported on analytical views/i)).toBeVisible();
    });
});
