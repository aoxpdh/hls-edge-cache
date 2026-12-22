# HLS Edge Cache · Individual final project

Daehyeon Jo · Individual Computer Network project · December 22, 2026

This project measures how a Go edge cache affects the first frame of a 720p HLS stream. The edge serves versioned media, reserves part of its 32 MiB cache for startup objects, and shares one origin fetch across concurrent misses. The [public playback demo](https://hls.dannyjo.world/) shows the existing deployment. This repository contains the tested opt-in playlist/init reservation, the two media fixtures, and the benchmark runners.

With 25 MiB of cache pressure and an 84 ms origin wait, the opt-in improved first-frame time in all 12 paired runs for each clip (median paired gains of 142.3 ms for CHARGE and 167.3 ms for Big Buck Bunny). A separate HTTP catalog replay found 13.6 and 7.8 percentage-point increases in fully cached starts over segment-only reservation for the 12- and 48-title catalogs. Plain LRU transferred the least origin data in both replays.

| Item | Where to find it |
| --- | --- |
| Go edge server, cache, and tests | Repository root |
| Browser and HTTP benchmark tools | [benchmark/](benchmark/) |
| Experiment summaries | [docs/results/final/](docs/results/final/) |
| TCP, request collapse and simulation methods | [Engineering notes](docs/engineering.md) |
| Test media and credits | [media/ATTRIBUTION.md](media/ATTRIBUTION.md) |

## Play the bundled demo

From the repository root, run with Go 1.23+ and Python 3:

```sh
python3 scripts/local-demo.py --policy startup+init-reserved
```

Open `http://127.0.0.1:18242/` in Chrome and compare **Play from origin** with **Play from cache**. The dashboard marks when the first frame appears and shows the HTTP cache status for individual requests. The cache path warms the clip before the timer begins. The local player uses the bundled CHARGE media and hls.js. Ctrl+C stops the demo servers.

The Docker Compose entry point is also available. Set `HLS_MEDIA_DIR` to serve another directory of versioned HLS fixtures.

```sh
docker compose up --build
```

## Reproduce the browser benchmark

Install **Go 1.23+**, **Node.js 20+ with npm**, and **Google Chrome** in its standard location. Clone the repository and run:

```sh
npm ci
npm run reproduce
```

`npm ci` installs the Playwright version pinned by the lockfile. The harness uses installed Google Chrome for H.264 playback. The media clips and hls.js are included. After dependency installation, the test runs over loopback with no external media downloads and requires no Docker. A full run uses 12 matched pairs for each of eight scenarios (192 plays). The duration depends on the host.

`npm run reproduce -- 2` runs a short check with all eight scenarios. To run only the Go tests, use `npm test`. Values from a new run can vary with Chrome version, machine load and scheduling; the cache assertions check the expected behavior on every play.

The command first runs the Go tests, then builds the edge and saves `runs.jsonl`, `pairs.csv` and `summary.json` in a unique `results/browser-…/` directory. Its header records Chrome and tool versions, and every play records timing, response headers, and origin paths. Failed trials are recorded before the run stops. Use `node benchmark/summarize.cjs path/to/runs.jsonl` to recompute the CSV and summary from a run.

[Browser matrix results](docs/results/final/browser-matrix-summary.json)

## Reproduce the HTTP catalog replay

From the repository root, run:

```sh
mkdir -p results
go test -timeout 10m -run '^TestCatalogReplay$' -count=1 -v -args -catalog-replay-out results/catalog-replay.json
python3 benchmark/catalog_summary.py results/catalog-replay.json
```

This replay uses only Go and Python 3. It runs five matched traces for each of two catalog sizes and three cache policies, with a 32 MiB cache in every case. Each trace generates 144 viewer sessions with Zipf popularity (exponent 1.0), a reshuffle at the midpoint and a mix of early exits and longer views. The first 28 sessions warm the cache. The remaining 116 per seed contribute to the measurements. The harness sends actual loopback HTTP requests in the generated order and serves synthetic bodies at sizes measured from HLS clips.

A start is fully cached when the playlist, initialization file and first segment all hit. Origin MB per view counts payload bytes measured independently at the origin and divides by measured sessions; MB is decimal. The opt-in improved fully cached starts in all five paired seeds for each catalog. The gain ranged from 8.6 to 17.2 percentage points for 12 titles and from 5.2 to 12.9 for 48 titles. Mean origin payload stayed within 0.002 MB per view of the segment-only policy in both cases. Against plain LRU the opt-in gave more fully cached starts and used more origin data per view.

For a quick check, add `-catalog-replay-seeds 1 -catalog-replay-sessions 32` after the output flag. The generated `catalog-paired.csv` keeps each paired case and `catalog-summary.json` gives policy means and the spread of the opt-in's changes across seeds.

[Catalog replay results](docs/results/final/catalog-summary.json)

## What is being compared

- `startup-reserved` reserves an 8 MiB pool for the first two segments, within a 32 MiB cache. `startup+init-reserved` uses the same pool and also reserves the manifest and init object. Both are enabled through `CACHE_POLICY`.
- The matrix crosses two versioned 720p VOD clips (CHARGE and Big Buck Bunny), 0 or 84 ms of application-level origin response delay, and 0 or 25 MiB of cache pressure.
- Each trial starts a new Go edge and a new browser context, disables the Chrome HTTP cache and primes the manifest, init and segments 0–1. The pressure run then requests 25 distinct 1 MiB filler objects. Priming is outside the playback timer. Policies alternate within the matched trials.
- First-frame time runs from `hls.loadSource` to Chrome's video-frame presentation timestamp. HTTP response headers and origin logs independently check the manifest, init and first segment. A positive paired difference (`existing minus opt-in`) means the opt-in is faster.
- The separate Go test uses a scaled deterministic request trace and checks the HTTP status, body, cache decision and origin counts. It does not estimate browser timing.

## Scope

The Chrome benchmark covers two pre-encoded VOD clips, fixed priming and one local browser. Its 84 ms setting is an application response wait. The catalog replay tests generated viewing patterns and measures cache hits and origin traffic over loopback. The results apply to these workloads. Live playlist freshness and wide-area jitter remain open.
