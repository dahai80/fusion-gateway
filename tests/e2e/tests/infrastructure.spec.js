const { test, expect } = require('../fixtures');

test('disposable gateway and fake upstream are healthy', async ({ request }) => {
    test.skip(!process.env.FG_DISPOSABLE_HARNESS, 'requires the disposable loopback harness');
    const health = await request.get('/healthz');
    expect(health.status()).toBe(200);
    expect(await health.text()).toBe('ok');
    const probeURL = new URL(process.env.FG_REPLAY_PROBE_URL);
    expect(['127.0.0.1', 'localhost', '::1']).toContain(probeURL.hostname);
    const probe = await request.get(probeURL.toString());
    expect(probe.status()).toBe(200);
    const fixture = await probe.json();
    expect(fixture.fixture).toBe('fusion-gateway-investigation-e2e');
});
