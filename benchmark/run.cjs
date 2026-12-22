const assert = require('node:assert/strict');
const { execFileSync, spawn } = require('node:child_process');
const { once } = require('node:events');
const fs = require('node:fs/promises');
const http = require('node:http');
const net = require('node:net');
const os = require('node:os');
const path = require('node:path');
const { setTimeout: wait } = require('node:timers/promises');
const { chromium } = require('playwright');
const { summarize } = require('./summarize.cjs');

const BASELINE = 'startup-reserved';
const EXPERIMENTAL = 'startup+init-reserved';
const POLICIES = [BASELINE, EXPERIMENTAL];
const STARTUP = ['index.m3u8', 'init.mp4', 'segment-000.m4s', 'segment-001.m4s'];
const FILL_BYTES = 1 << 20;
const CLIPS = ['charge', 'bbb'];
const SCENARIOS = [
  { id: 'charge-84-pressure', clip: 'charge', delayMs: 84, pressureMiB: 25 },
  { id: 'charge-84-control', clip: 'charge', delayMs: 84, pressureMiB: 0 },
  { id: 'bbb-84-pressure', clip: 'bbb', delayMs: 84, pressureMiB: 25 },
  { id: 'bbb-84-control', clip: 'bbb', delayMs: 84, pressureMiB: 0 },
  { id: 'charge-0-pressure', clip: 'charge', delayMs: 0, pressureMiB: 25 },
  { id: 'charge-0-control', clip: 'charge', delayMs: 0, pressureMiB: 0 },
  { id: 'bbb-0-pressure', clip: 'bbb', delayMs: 0, pressureMiB: 25 },
  { id: 'bbb-0-control', clip: 'bbb', delayMs: 0, pressureMiB: 0 },
];
const root = path.resolve(__dirname, '..');
const pairCount = Number(process.argv[2] ?? '12');
const clipPath = clip => '/hls/' + clip + '/v1/720p/';

const player = clip => `<!doctype html><meta charset="utf-8">
<title>HLS startup policy benchmark</title>
<video muted playsinline preload="none"></video>
<button disabled>Play</button><script src="/assets/hls.min.js"></script>
<script>
const video = document.querySelector('video');
const button = document.querySelector('button');
const state = window.result = {hls: Hls.version, errors: []};
const hls = new Hls();
hls.on(Hls.Events.ERROR, (_, data) => {
  if (data.fatal) state.errors.push(data.type + ': ' + data.details);
});
hls.once(Hls.Events.MEDIA_ATTACHED, () => button.disabled = false);
hls.attachMedia(video);
button.addEventListener('click', () => {
  if (!video.requestVideoFrameCallback) {
    state.errors.push('requestVideoFrameCallback unavailable');
    return;
  }
  video.requestVideoFrameCallback((_, metadata) => {
    state.firstFrameAt = metadata.presentationTime;
    state.width = video.videoWidth;
    state.height = video.videoHeight;
  });
  state.loadSourceAt = performance.now();
  hls.loadSource('${clipPath(clip)}index.m3u8');
  video.play().catch(error => state.errors.push(error.message));
}, {once: true});
</script>`;

async function listen(server) {
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  return server.address().port;
}

async function freePort() {
  const server = net.createServer();
  const port = await listen(server);
  await new Promise(resolve => server.close(resolve));
  return port;
}

async function startOrigin() {
  const content = new Map();
  for (const clip of CLIPS) {
    const prefix = clipPath(clip);
    const directory = path.join(root, 'media', prefix);
    const manifest = await fs.readFile(path.join(directory, 'index.m3u8'), 'utf8');
    const segments = manifest.split(/\r?\n/).filter(line => /^segment-\d{3}\.m4s$/.test(line));
    assert.equal(segments.length, 30, clip + ' fixture should contain 30 segments');
    for (const name of ['index.m3u8', 'init.mp4', ...segments]) {
      content.set(prefix + name, await fs.readFile(path.join(directory, name)));
    }
  }
  const filler = Buffer.alloc(FILL_BYTES);
  const origin = {
    measurement: null,
    visits: [],
    server: http.createServer(async (request, response) => {
      const url = request.url;
      const isFiller = /^\/hls\/pressure-\d+\/v1\/720p\/segment-002\.m4s$/.test(url);
      const body = isFiller ? filler : content.get(url);
      if (!body) { response.writeHead(404).end(); return; }
      const mediaType = url.endsWith('.m3u8') ? 'application/vnd.apple.mpegurl' : 'video/mp4';
      if (origin.measurement) {
        origin.visits.push(url);
        if (origin.measurement.delayMs) await wait(origin.measurement.delayMs);
      }
      response.writeHead(200, {'Content-Type': mediaType, 'Content-Length': body.length});
      response.end(body);
    }),
  };
  origin.port = await listen(origin.server);
  return origin;
}

async function fetchAndDrain(address, pathname) {
  const response = await fetch(address + pathname, {signal: AbortSignal.timeout(5000)});
  assert.equal(response.status, 200, pathname);
  await response.arrayBuffer();
  const status = response.headers.get('cache-status');
  assert.match(status || '', /stored/, pathname);
}

async function runTrial(browser, origin, web, binary, policy, scenario, pair, order) {
  const port = await freePort();
  const address = 'http://127.0.0.1:' + port;
  const prefix = clipPath(scenario.clip);
  const edge = spawn(binary, [], {
    env: {...process.env, ORIGIN_URL: 'http://127.0.0.1:' + origin.port,
      LISTEN_ADDR: '127.0.0.1:' + port, CACHE_POLICY: policy, WEB_ROOT: web, COALESCE: 'on'},
    stdio: ['ignore', 'ignore', 'inherit'],
  });
  const edgeClosed = once(edge, 'exit');
  let context;
  try {
    for (let index = 0; ; index++) {
      try {
        const health = await fetch(address + '/' + scenario.clip + '.html', {signal: AbortSignal.timeout(500)});
        assert.equal(health.status, 200);
        await health.arrayBuffer();
        break;
      } catch (error) {
        if (index === 49 || edge.exitCode !== null) throw error;
        await wait(30);
      }
    }
    origin.measurement = null;
    for (const name of STARTUP) await fetchAndDrain(address, prefix + name);
    for (let index = 0; index < scenario.pressureMiB; index++) {
      await fetchAndDrain(address, '/hls/pressure-' + index + '/v1/720p/segment-002.m4s');
    }
    origin.visits = [];
    origin.measurement = scenario;
    context = await browser.newContext({ serviceWorkers: 'block', viewport: {width: 880, height: 600} });
    const page = await context.newPage();
    const session = await context.newCDPSession(page);
    await session.send('Network.enable');
    await session.send('Network.setCacheDisabled', {cacheDisabled: true});
    const responses = [];
    const errors = [];
    page.on('pageerror', error => errors.push(error.message));
    page.on('response', response => {
      const pathname = new URL(response.url()).pathname;
      if (pathname.startsWith(prefix)) responses.push({
        name: pathname.slice(prefix.length), status: response.status(), cache: response.headers()['cache-status'],
      });
    });
    await page.goto(address + '/' + scenario.clip + '.html');
    await page.locator('button').click({timeout: 7000});
    await page.waitForFunction(() => window.result.firstFrameAt || window.result.errors.length, null, {timeout: 8000});
    const frame = await page.evaluate(() => window.result);
    assert.deepEqual([...errors, ...frame.errors], []);
    assert.equal(frame.width, 1280);
    assert.equal(frame.height, 720);
    const firstFrameMs = +(frame.firstFrameAt - frame.loadSourceAt).toFixed(1);
    assert(firstFrameMs > 0);
    const startup = {};
    for (const name of STARTUP.slice(0, 3)) {
      const response = responses.find(item => item.name === name);
      assert.equal(response?.status, 200, name);
      const miss = scenario.pressureMiB > 0 && policy === BASELINE && name !== 'segment-000.m4s';
      assert.match(response.cache, miss ? /stored/ : /^edge; hit$/, name);
      assert.equal(origin.visits.includes(prefix + name), miss, name);
      startup[name] = miss ? 'MISS' : 'HIT';
    }
    return {scenario: scenario.id, pair, order, policy, firstFrameMs, startup,
      responses, originRequests: [...origin.visits], hls: frame.hls};
  } finally {
    await context?.close();
    if (edge.exitCode === null) edge.kill('SIGTERM');
    await edgeClosed;
  }
}

async function main() {
  assert(Number.isSafeInteger(pairCount) && pairCount >= 2 && pairCount % 2 === 0,
    'Provide an even number of pairs (at least two) to balance policy order');
  const results = path.join(root, 'results');
  await fs.mkdir(results, {recursive: true});
  const directory = await fs.mkdtemp(path.join(results, 'browser-'));
  const output = path.join(directory, 'runs.jsonl');
  const scratch = await fs.mkdtemp(path.join(os.tmpdir(), 'hls-benchmark-'));
  const web = path.join(scratch, 'web');
  const binary = path.join(scratch, process.platform === 'win32' ? 'edge.exe' : 'edge');
  let origin;
  let browser;
  try {
    await fs.mkdir(path.join(web, 'assets'), {recursive: true});
    await fs.copyFile(path.join(root, 'web/assets/hls.min.js'), path.join(web, 'assets/hls.min.js'));
    for (const clip of CLIPS) await fs.writeFile(path.join(web, clip + '.html'), player(clip));
    execFileSync('go', ['build', '-o', binary, '.'], {cwd: root, stdio: 'inherit'});
    origin = await startOrigin();
    browser = await chromium.launch({channel: 'chrome', headless: true});
    const metadata = {
      chrome: browser.version(), node: process.version, platform: process.platform,
      architecture: process.arch, osRelease: os.release(),
      go: execFileSync('go', ['version'], {encoding: 'utf8'}).trim(),
      playwright: require('playwright/package.json').version, startedAt: new Date().toISOString(),
      policyCacheBytes: 32 << 20, reservedBytes: 8 << 20, pressureObjectBytes: FILL_BYTES,
      requestedPairsPerScenario: pairCount, scenarios: SCENARIOS,
    };
    await fs.writeFile(output, JSON.stringify({type: 'metadata', ...metadata}) + '\n');
    for (let pair = 1; pair <= pairCount; pair++) {
      const rotation = Math.floor((pair - 1) / 2) % SCENARIOS.length;
      const rotated = [...SCENARIOS.slice(rotation), ...SCENARIOS.slice(0, rotation)];
      for (const scenario of (pair % 2 ? rotated : rotated.reverse())) {
        const order = pair % 2 ? POLICIES : [...POLICIES].reverse();
        for (const [index, policy] of order.entries()) {
          try {
            const result = await runTrial(browser, origin, web, binary, policy, scenario, pair, index + 1);
            await fs.appendFile(output, JSON.stringify({type: 'run', ...result}) + '\n');
          } catch (error) {
            await fs.appendFile(output, JSON.stringify({
              type: 'failure', scenario: scenario.id, pair, policy, error: error.message,
            }) + '\n');
            throw error;
          }
        }
      }
      console.log('Completed paired trials across all eight scenarios: ' + pair + '/' + pairCount);
    }
    const totals = await summarize(output);
    console.table(totals);
    console.log('Results: ' + directory);
  } finally {
    await browser?.close();
    if (origin) {
      origin.server.closeAllConnections();
      await new Promise(resolve => origin.server.close(resolve));
    }
    await fs.rm(scratch, {recursive: true, force: true});
  }
}

main().catch(error => { console.error(error); process.exitCode = 1; });
