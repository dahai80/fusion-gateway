// Global setup for the admin E2E suite.
//
// Runs exactly ONCE per `playwright test` invocation, outside all workers.
// Backs up the user's config.yaml to a stable path under tests/e2e so the
// mutating config-PUT tests can never leave the live gateway in a changed
// state. global-teardown.js restores it. This replaces the per-file
// beforeAll/afterAll backup which raced across spec files and left config
// polluted.

const fs = require('fs');
const path = require('path');

const CFG = process.env.FG_CONFIG || path.resolve(__dirname, '../../config.yaml');
const BAK = path.resolve(__dirname, '.config-backup.yaml');

async function globalSetup() {
    if (process.env.FG_DISPOSABLE_HARNESS) {
        const root = fs.realpathSync(process.env.FG_DISPOSABLE_HARNESS);
        const config = fs.realpathSync(CFG);
        if (config !== path.join(root, 'config.yaml')) {
            throw new Error('disposable config must be the harness-owned config.yaml');
        }
        const base = new URL(process.env.FG_BASE);
        const probe = new URL(process.env.FG_REPLAY_PROBE_URL);
        for (const url of [base, probe]) {
            if (url.protocol !== 'http:' || !['127.0.0.1', 'localhost', '::1'].includes(url.hostname)) {
                throw new Error('disposable E2E targets must use HTTP loopback URLs');
            }
        }
        console.log(`[global-setup] disposable config verified: ${config}`);
        const { request } = require('@playwright/test');
        const context = await request.newContext({ baseURL: base.toString() });
        try {
            const response = await context.get(probe.toString());
            if (response.status() !== 200) {
                throw new Error(`fake upstream fixture probe returned ${response.status()}`);
            }
            const fixture = await response.json();
            if (fixture.fixture !== 'fusion-gateway-investigation-e2e' || fixture.count !== 0) {
                throw new Error('fake upstream dispatch counter must start at zero');
            }
        } finally {
            await context.dispose();
        }
        return;
    }
    if (!fs.existsSync(CFG)) {
        throw new Error(`config.yaml not found at ${CFG} — set FG_CONFIG to the gateway config path`);
    }
    fs.copyFileSync(CFG, BAK);
    console.log(`[global-setup] config backed up: ${CFG} -> ${BAK}`);
}

module.exports = globalSetup;
module.exports.CFG = CFG;
module.exports.BAK = BAK;
