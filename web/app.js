// Local HLS playback demo.
//
// A playback ID ties the HLS responses to a single attempt in the edge and
// origin logs. The comparison uses the monotonic clock and excludes cache warming.
(() => {
  'use strict';

  const SOURCE_URL = '/hls/charge/v1/720p/index.m3u8';
  const PLAYBACK_ID_HEADER = 'X-Playback-ID';
  const FIRST_FRAME_TIMEOUT_MS = 30000;
  const MIN_COMPARISON_RUNS = 3;

  const video = document.getElementById('video');
  const statusEl = document.getElementById('status');
  const playbackIdEl = document.getElementById('playback-id');
  const aboutEl = document.getElementById('about');
  const comparisonEl = document.getElementById('comparison');
  const routes = {
    origin: {
      card: document.getElementById('origin-card'),
      button: document.getElementById('start-origin'),
      frame: document.getElementById('origin-first-frame'),
      requests: document.getElementById('origin-requests'),
      samplesEl: document.getElementById('origin-samples'),
      samples: [],
    },
    cache: {
      card: document.getElementById('cache-card'),
      button: document.getElementById('start'),
      frame: document.getElementById('first-frame'),
      requests: document.getElementById('cache-requests'),
      samplesEl: document.getElementById('cache-samples'),
      samples: [],
    },
  };

  const Hls = window.Hls;
  const hasFrameCallback =
    typeof HTMLVideoElement !== 'undefined' &&
    'requestVideoFrameCallback' in HTMLVideoElement.prototype;

  let current = null;
  let prepared = null;

  // ---- Result and UI ------------------------------------------------------

  function publishResult(playbackId, firstFrameMs, error) {
    window.playbackResult = Object.freeze({ playbackId, firstFrameMs, error });
  }

  function setStatus(state, text) {
    statusEl.dataset.state = state;
    statusEl.textContent = text;
  }

  async function showLocations() {
    try {
      const response = await fetch('/locations.json?v=2');
      if (!response.ok) return;
      const locations = await response.json();
      for (const route of Object.keys(routes)) {
        const label = locations?.[route];
        if (typeof label === 'string' && label.trim()) {
          document.getElementById(`${route}-location`).textContent = label.trim();
        }
      }
    } catch {
      // The page already shows its default location labels.
    }
  }

  function formatMs(ms) {
    return `${ms.toFixed(1)} ms`;
  }

  function summarize(samples) {
    if (samples.length === 0) return null;
    const times = samples.map(sample => sample.firstFrameMs).sort((a, b) => a - b);
    const middle = Math.floor(times.length / 2);
    return {
      median: (times[Math.floor((times.length - 1) / 2)] + times[middle]) / 2,
      min: times[0],
      max: times.at(-1),
    };
  }

  function renderResults() {
    const summaries = {};
    for (const [name, route] of Object.entries(routes)) {
      const { samples } = route;
      const summary = summarize(samples);
      summaries[name] = summary;
      route.card.classList.toggle('is-current', current?.route === name);
      route.frame.textContent = summary ? formatMs(summary.median) : '—';
      route.requests.textContent = summary ? String(samples.at(-1).originRequests) : '—';
      route.samplesEl.textContent = `${samples.length} ${samples.length === 1 ? 'run' : 'runs'}`;
      if (samples.length > 1) {
        route.samplesEl.textContent += ` · ${summary.min.toFixed(1)}–${formatMs(summary.max)}`;
      }
    }

    if (Object.values(routes).some(route => route.samples.length < MIN_COMPARISON_RUNS)) {
      comparisonEl.textContent = `Run each route at least ${MIN_COMPARISON_RUNS} times to compare.`;
      return;
    }
    const { origin, cache } = summaries;
    if (origin.min <= cache.max && cache.min <= origin.max) {
      comparisonEl.textContent = 'The measured ranges overlap. Either route can be faster on a given run.';
      return;
    }
    const difference = origin.median - cache.median;
    const faster = difference > 0 ? 'Edge cache' : 'Origin';
    comparisonEl.textContent = `${faster} reached the first frame ${formatMs(Math.abs(difference))} sooner at the median.`;
  }

  // ---- Helpers ------------------------------------------------------------

  function createPlaybackId() {
    if (typeof crypto.randomUUID === 'function') return crypto.randomUUID();
    // randomUUID needs a secure context; getRandomValues does not.
    const bytes = crypto.getRandomValues(new Uint8Array(16));
    bytes[6] = (bytes[6] & 0x0f) | 0x40;
    bytes[8] = (bytes[8] & 0x3f) | 0x80;
    const hex = Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
    return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`;
  }

  function describeHlsError(data) {
    const code = data.response && data.response.code;
    const http = code ? ` (HTTP ${code})` : '';
    return `${data.type}: ${data.details}${http}`;
  }

  function describeMediaError(err) {
    const names = { 1: 'aborted', 2: 'network error', 3: 'decode error', 4: 'source not supported' };
    const base = `Media ${names[err.code] || `error ${err.code}`}`;
    return err.message ? `${base}: ${err.message}` : base;
  }

  // ---- Attempt lifecycle --------------------------------------------------

  function isCurrent(attempt) {
    return current === attempt && attempt.active;
  }

  function stopAttempt(attempt) {
    attempt.active = false;
    clearTimeout(attempt.timeoutId);
    if (attempt.frameHandle !== null) {
      video.cancelVideoFrameCallback(attempt.frameHandle);
      attempt.frameHandle = null;
    }
    attempt.listeners.abort();
    if (attempt.hls) {
      attempt.hls.destroy();
      attempt.hls = null;
    }
  }

  function resetVideo() {
    video.pause();
    video.removeAttribute('src');
    video.load(); // drops the previous stream and its last frame
  }

  function discardPrepared(session) {
    if (!session || prepared !== session) return;
    prepared = null;
    session.hls.destroy();
    resetVideo();
  }

  function newPlaybackSession() {
    const session = { attempt: null, hls: null, ready: null };
    session.hls = new Hls({
      loader: Hls.DefaultConfig.loader,
      xhrSetup(xhr, url) {
        const attempt = session.attempt;
        if (!attempt) return;
        // hls.js accepts a request that xhrSetup has already opened.
        if (xhr.readyState === XMLHttpRequest.UNSENT) xhr.open('GET', url, true);
        xhr.setRequestHeader(PLAYBACK_ID_HEADER, attempt.playbackId);
        if (attempt.route === 'origin') xhr.setRequestHeader('X-Cache-Mode', 'bypass');
        xhr.addEventListener('readystatechange', function trackOriginResponse() {
          if (xhr.readyState < XMLHttpRequest.HEADERS_RECEIVED) return;
          xhr.removeEventListener('readystatechange', trackOriginResponse);
          const cacheStatus = xhr.getResponseHeader('Cache-Status');
          if (cacheStatus?.includes('fwd=') && attempt.firstFrameMs === null) {
            attempt.originResponses.push(performance.now());
          }
        });
      },
    });
    session.ready = new Promise(resolve => session.hls.once(Hls.Events.MEDIA_ATTACHED, resolve));
    session.hls.on(Hls.Events.ERROR, (_event, data) => {
      if (!data.fatal) return;
      if (session.attempt) fail(session.attempt, describeHlsError(data));
      else discardPrepared(session);
    });
    return session;
  }

  function prepareMedia() {
    if (!Hls || !Hls.isSupported()) return;
    try {
      prepared = newPlaybackSession();
      // Connecting MediaSource needs no playlist or media request.
      prepared.hls.attachMedia(video);
    } catch {
      discardPrepared(prepared);
    }
  }

  function recordFirstFrame(attempt, frameTime) {
    if (!isCurrent(attempt) || attempt.firstFrameMs !== null || attempt.error !== null) return;
    clearTimeout(attempt.timeoutId);
    attempt.firstFrameMs = Math.max(0, Math.round((frameTime - attempt.startAt) * 10) / 10);
    const originRequests = attempt.originResponses.filter(time => time <= frameTime).length;
    const route = routes[attempt.route];
    route.samples.push({ firstFrameMs: attempt.firstFrameMs, originRequests });
    publishResult(attempt.playbackId, attempt.firstFrameMs, null);
    setStatus(video.paused ? 'paused' : 'playing', video.paused ? 'Paused' : 'Playing');
    renderResults();
  }

  function fail(attempt, message) {
    if (!isCurrent(attempt) || attempt.error !== null) return;
    attempt.error = message;
    publishResult(attempt.playbackId, attempt.firstFrameMs, message);
    setStatus('error', message);
    // Stop loading but leave the error on screen until the next start.
    clearTimeout(attempt.timeoutId);
    attempt.listeners.abort();
    if (attempt.frameHandle !== null) {
      video.cancelVideoFrameCallback(attempt.frameHandle);
      attempt.frameHandle = null;
    }
    if (attempt.hls) {
      attempt.hls.destroy();
      attempt.hls = null;
    }
  }

  function watchFirstFrame(attempt) {
    if (hasFrameCallback) {
      // Register before loading the stream so the first callback belongs to
      // this attempt. presentationTime is when the first frame was
      // handed to the compositor, on the performance.now() clock.
      attempt.frameHandle = video.requestVideoFrameCallback((now, metadata) => {
        attempt.frameHandle = null;
        const t = metadata && typeof metadata.presentationTime === 'number' ? metadata.presentationTime : now;
        recordFirstFrame(attempt, t);
      });
    } else {
      // Approximation: the next animation frame after playback starts.
      video.addEventListener(
        'playing',
        () => requestAnimationFrame((ts) => recordFirstFrame(attempt, ts)),
        { once: true, signal: attempt.listeners.signal },
      );
    }
  }

  function watchPlaybackState(attempt) {
    const { signal } = attempt.listeners;
    const update = (state, text) => () => {
      if (isCurrent(attempt) && attempt.firstFrameMs !== null && attempt.error === null) setStatus(state, text);
    };
    video.addEventListener('playing', update('playing', 'Playing'), { signal });
    video.addEventListener('pause', update('paused', 'Paused'), { signal });
    video.addEventListener('waiting', update('loading', 'Buffering…'), { signal });
    video.addEventListener('ended', update('paused', 'Playback ended'), { signal });
    video.addEventListener(
      'error',
      () => {
        // A queued error from a previous source would find video.error reset.
        if (video.error) fail(attempt, describeMediaError(video.error));
      },
      { signal },
    );
  }

  async function start(routeName) {
    if (current) stopAttempt(current);
    if (!prepared) resetVideo();

    const attempt = {
      playbackId: createPlaybackId(),
      route: routeName,
      startAt: null,
      originResponses: [],
      active: true,
      firstFrameMs: null,
      error: null,
      hls: null,
      frameHandle: null,
      timeoutId: 0,
      listeners: new AbortController(),
    };
    current = attempt;

    renderResults();
    publishResult(attempt.playbackId, null, null);
    playbackIdEl.textContent = attempt.playbackId;

    if (!Hls) {
      fail(attempt, 'Could not load the player. Refresh the page to retry.');
      return;
    }
    if (!Hls.isSupported()) {
      fail(attempt, 'This browser does not support HLS playback in this player.');
      return;
    }

    if (routeName === 'cache') {
      setStatus('loading', 'Warming the edge cache…');
      attempt.timeoutId = setTimeout(() => fail(attempt, 'The edge cache took too long to warm.'), FIRST_FRAME_TIMEOUT_MS);
      try {
        const response = await fetch('/demo/warm', { method: 'POST', signal: attempt.listeners.signal });
        if (!response.ok) throw new Error('cache warming failed');
      } catch {
        if (isCurrent(attempt)) fail(attempt, 'Could not warm the edge cache. Try again.');
        return;
      }
      if (!isCurrent(attempt) || attempt.error) return;
      clearTimeout(attempt.timeoutId);
    }

    setStatus('loading', 'Preparing the player…');
    video.controls = true;
    watchPlaybackState(attempt);

    const pending = prepared;
    prepared = null;
    const session = pending ?? newPlaybackSession();
    session.attempt = attempt;
    const hls = session.hls;
    attempt.hls = hls;
    attempt.timeoutId = setTimeout(() => fail(attempt, 'The player took too long to initialize.'), FIRST_FRAME_TIMEOUT_MS);
    const canceled = new Promise(resolve => {
      attempt.listeners.signal.addEventListener('abort', resolve, { once: true });
    });
    try {
      if (!pending) hls.attachMedia(video);
      await Promise.race([session.ready, canceled]);
    } catch {
      fail(attempt, 'Could not initialize the player. Try again.');
      return;
    }
    if (!isCurrent(attempt) || attempt.error) return;
    clearTimeout(attempt.timeoutId);

    setStatus('loading', 'Loading the first frame…');
    watchFirstFrame(attempt);
    attempt.timeoutId = setTimeout(() => {
      fail(attempt, 'Timed out waiting for the first frame.');
    }, FIRST_FRAME_TIMEOUT_MS);

    attempt.startAt = performance.now();
    hls.loadSource(SOURCE_URL);

    const playing = video.play();
    if (playing && typeof playing.catch === 'function') {
      playing.catch((err) => {
        // AbortError means the load was interrupted (restart or teardown);
        // real failures surface through the hls.js or media error paths.
        if (err && err.name === 'AbortError') return;
        fail(attempt, 'Could not start playback. Try again.');
      });
    }
  }

  // ---- Init ---------------------------------------------------------------

  publishResult(null, null, null);

  if (!hasFrameCallback) aboutEl.textContent += ' First-frame timing is approximate in this browser.';
  if (!Hls) setStatus('error', 'Could not load the player.');

  for (const [name, route] of Object.entries(routes)) {
    route.button.addEventListener('click', () => start(name));
  }
  renderResults();
  prepareMedia();
  showLocations();
})();
