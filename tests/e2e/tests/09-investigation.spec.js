// Unified investigation state (Task 7) — a shared absolute window plus
// supported filters must survive navigation between Explorer and Latency.
//
// Requires a live gateway with persistence enabled and request logs covering
// both stream states inside the selected window. Skips entirely unless
// FG_BASE and FG_CONFIG point at a running disposable test instance; never
// run against production.

const { test, expect, login, adminApi, openAsAdmin } = require('../fixtures');

const RUN = Boolean(process.env.FG_BASE && process.env.FG_CONFIG);

test.describe('confirmed replay', () => {
    test.skip(!RUN, 'set FG_BASE and FG_CONFIG to run the disposable confirmed-replay E2E');
    test.skip(!process.env.FG_REPLAY_PROBE_URL, 'disposable replay probe URL is required');

    test('requires confirmation and returns normalized original/new evidence', async ({ page }) => {
        const { token } = await login(page);
        const api = adminApi(page, token);
        const now = new Date();
        const from = new Date(now.getTime() - 24 * 3600 * 1000);
        const search = await api('POST', '/insights/logs/search', {
            from: from.toISOString(), to: now.toISOString(),
            request_id: 'e2e-replay-original', limit: 1, offset: 0,
        });
        expect(search.status()).toBe(200);
        const rows = (await search.json()).rows || [];
        expect(rows).toHaveLength(1);

        const params = new URLSearchParams({
            from: from.toISOString(), to: now.toISOString(), timezone: 'UTC',
            granularity: 'hour', population: 'all_requests', request_id: 'e2e-replay-original',
        });
        await openAsAdmin(page, token, `/admin/insights/explorer?${params.toString()}`);
        await page.getByRole('button', { name: 'Replay', exact: true }).click();
        const confirmation = page.getByRole('dialog', { name: 'Confirm live replay' });
        await expect(confirmation).toBeVisible();
        await expect(confirmation).toContainText('new live inference request');
        await expect(confirmation).toContainText('forces non-streaming');
        await expect(confirmation).toContainText('strips credential-shaped fields');
        await expect(confirmation).toContainText('may continue after browser disconnect');
        const probeURL = new URL(process.env.FG_REPLAY_PROBE_URL);
        const countDispatches = async () => {
            const response = await page.request.get(probeURL.toString());
            expect(response.status()).toBe(200);
            return (await response.json()).count;
        };
        expect(await countDispatches()).toBe(0);

        await confirmation.getByRole('button', { name: 'Confirm replay' }).click();
        const evidence = page.getByRole('dialog', { name: 'Replay evidence' });
        await expect(evidence).toBeVisible({ timeout: 30_000 });
        await expect(evidence).toContainText('e2e-replay-original');
        await expect(evidence).toContainText(/replay-[0-9a-f]{32}/);
        await expect(evidence).toContainText('completed');
        expect(await countDispatches()).toBe(1);
        await expect(evidence).toContainText('stream_forced_false');
        await expect(evidence).toContainText('credentials_stripped');
        await expect(evidence).toContainText('stream=false');
        await expect(evidence).not.toContainText('captured-secret');
    });
});

test.describe('investigation: shared state across views', () => {
    test.skip(!RUN, 'set FG_BASE and FG_CONFIG to run the live investigation E2E');

    test('export reproduces absolute investigation metadata and honest terminal state', async ({ page }) => {
        const { token } = await login(page);
        const api = adminApi(page, token);
        const now = new Date(Math.floor(Date.now() / 1000) * 1000);
        const from = new Date(now.getTime() - 24 * 3600 * 1000);
        const body = {
            investigation: {
                window: { from: from.toISOString(), to: now.toISOString(), timezone: 'UTC', granularity: 'hour' },
                population: 'all_requests',
                filters: { project_id: '', backend: '', backend_type: '', model: '', endpoint: '', scenario: '', is_stream: null, is_success: null },
                aggregation_version: 'v1',
            },
            filters: {}, limit: 10000,
        };
        const response = await api('POST', '/insights/export', body);
        expect(response.status()).toBe(200);
        expect(response.headers()['content-type']).toContain('application/x-ndjson');
        const text = await response.text();
        const records = text.trim().split('\n').map((line) => JSON.parse(line));
        const metadata = records[0];
        const terminal = records.at(-1);
        expect(metadata.record_type).toBe('metadata');
        expect(metadata.version).toBe('fusion.gateway.investigation-export.v1');
        expect(new Date(metadata.investigation.window.from).getTime()).toBe(from.getTime());
        expect(new Date(metadata.investigation.window.to).getTime()).toBe(now.getTime());
        expect(metadata.investigation.population).toBe('all_requests');
        expect(metadata.aggregation_version).toBe('v1');
        expect(metadata.comparison_mode).toBe('observational');
        expect(metadata).toHaveProperty('recorded_cost');
        expect(metadata).toHaveProperty('current_price_estimate');
        expect(metadata.recorded_cost).not.toBe(metadata.current_price_estimate);
        expect(terminal.record_type).toBe('terminal');
        expect(['complete', 'failed']).toContain(terminal.outcome);
        expect(terminal.rows_written).toBe(records.filter((record) => record.record_type === 'row').length);
        if (metadata.coverage.truncated) {
            expect(metadata.coverage.limitations).toContain('row_cap_oldest_matching_rows');
            expect(metadata.coverage.returned_rows).toBeLessThan(metadata.coverage.total_rows);
        }
        expect(text).not.toMatch(/"req_body"\s*:|"resp_body"\s*:|"password"\s*:|"authorization"\s*:|"api_key"\s*:|postgres:\/\//i);
        for (const row of records.filter((record) => record.record_type === 'row')) {
            expect(row).not.toHaveProperty('current_price_estimate');
            expect(row.row).toHaveProperty('cost');
        }
    });

    test('capacity reports hardware coverage without fabricating samples', async ({ page }) => {
        const { token } = await login(page);
        const api = adminApi(page, token);
        const now = new Date();
        const from = new Date(now.getTime() - 24 * 3600 * 1000);
        const response = await api('GET', `/insights/hw-samples?from=${encodeURIComponent(from.toISOString())}&to=${encodeURIComponent(now.toISOString())}&limit=1`);
        expect(response.status()).toBe(200);
        const report = await response.json();
        expect(report.meta.coverage).toHaveProperty('limitations');
        expect(report.meta.coverage).toHaveProperty('returned_rows');
        expect(report.meta.coverage).toHaveProperty('total_rows');
        const params = new URLSearchParams({ from: from.toISOString(), to: now.toISOString(), timezone: 'UTC', granularity: 'hour', population: 'all_requests' });
        await openAsAdmin(page, token, `/admin/insights/capacity?${params.toString()}`);
        await expect(page.getByText('Hardware Capacity (memory / GPU / loaded models)', { exact: true })).toBeVisible({ timeout: 30_000 });
        if ((report.samples || []).length === 0 && (report.collection_errors || []).length === 0) {
            await expect(page.getByText('No hardware samples', { exact: true })).toBeVisible();
        } else {
            await expect(page.getByText(/\d+ of \d+ samples/)).toBeVisible();
        }
    });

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
        await expect(page.getByText('Latency (TTFT / TPOT)', { exact: true })).toBeVisible();
        await expect(page.getByText(/unsupported on analytical views/i)).toBeVisible();
    });
});
