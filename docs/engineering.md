# HLS Edge Cache

See the [repository README](../README.md) for the local demo and final benchmarks. Run the commands on this page from the repository root.

This local demo serves a 60-second HLS clip through a Go edge backed by a static Nginx origin. The edge uses byte-based LRU eviction with a total capacity of 32 MiB. Its HTTP responses and the two servers' logs show whether each object came from the origin or the edge.

## Prepare the clip

Install FFmpeg with `libx264`, ffprobe, and Docker Compose v2. Save the [official CHARGE film](https://www.youtube.com/watch?v=UXqq0ZvbOnk) locally and run the command from the repository root.

```sh
./scripts/prepare-media.sh /path/to/charge.webm ../자료/hls/charge/v1/720p 77
```

The command extracts `01:17–02:17` of *CHARGE* and encodes a 720p/24 fps H.264 and AAC-LC VOD with two-second fMP4 segments. To use a separate media directory, mount the directory above `charge/` via `HLS_MEDIA_DIR`. Keep each version path tied to one set of bytes.

*CHARGE* © 2022 Blender Foundation. The clip is trimmed, re-encoded, and segmented from the original film. The player poster is a resized frame taken at 01:28. [Official film](https://www.youtube.com/watch?v=UXqq0ZvbOnk) · [Production credits](https://studio.blender.org/projects/charge/pages/credits/) · [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/)

## Run and verify

```sh
docker compose up --build -d
curl --fail http://127.0.0.1:8080/healthz
```

Open `http://127.0.0.1:8080/` in Chrome. Choose **Play from origin** or **Play from cache**. The origin button forwards playback requests to the origin through the edge. The cache button first warms the demo clip at the edge. The cards show the median and observed range of first-frame times, plus the forwarded response count from the latest successful attempt. Both routes start timing after MediaSource is attached, immediately before the playlist request. The cache route warms the clip before timing. Browsers without the video frame callback display an approximation. Open **Measurement details** for the playback ID. Browser automation can read `window.playbackResult` for the current `playbackId`, `firstFrameMs`, and `error`.

To run the demo against an actual remote origin, host the prepared `hls/` directory on that server using `origin.conf`. Set `ORIGIN_URL` to the origin's base URL reachable from the edge container, then bring up only the edge.

```sh
ORIGIN_URL=http://origin.example.net:8080 docker compose up --build -d --no-deps edge
```

The cards describe where the origin and cache are hosted. To set deployment-specific location labels, mount a JSON file with the same `origin` and `cache` fields as `web/locations.json` at `/app/web/locations.json` inside the edge container.

To inspect a raw cold-to-warm cache transition, restart the edge and request the same segment twice.

```sh
docker compose restart edge
url=http://127.0.0.1:8080/hls/charge/v1/720p/segment-000.m4s
curl -fsS -D - -o /tmp/hls-first.m4s "$url"
curl -fsS -D - -o /tmp/hls-second.m4s "$url"
cmp /tmp/hls-first.m4s /tmp/hls-second.m4s
```

A cold cache fills the object with `Cache-Status: edge; fwd=uri-miss; stored`. The warm response has `Cache-Status: edge; hit`. Match the request IDs from the responses against both logs.

```sh
docker compose logs --no-log-prefix --no-color edge
docker compose logs --no-log-prefix --no-color origin
```

The first request ID should appear once at the edge as `MISS` and once at the origin for that path. The second should appear once at the edge as `HIT`. Check both response sizes and search the origin log for the warm request ID to verify that the origin received zero requests for it.

```sh
go test ./...
docker compose down
```

## Compare cache policies

The default `startup-reserved` policy reserves 8 MiB for the first two media segments of each versioned rendition. The remaining 24 MiB holds playlists, initialization files, and later media segments. Each pool evicts its own least recently used objects.

Select `lru` to use a single 32 MiB cache for the same workload. Changing the setting recreates the edge with an empty cache.

```sh
CACHE_POLICY=lru docker compose up -d edge
CACHE_POLICY=startup-reserved docker compose up -d edge
CACHE_POLICY=startup+init-reserved docker compose up -d edge
```

The experimental `startup+init-reserved` option puts the playlist and init file in the existing 8 MiB startup pool with segments 0 and 1. The 32 MiB total and the default `startup-reserved` policy are unchanged. `TestHTTPReplayMatchesCacheSimulation` verifies the same hit/miss decisions and response bytes over loopback HTTP for all three options using a scaled trace. It checks cache behavior, while the estimated impact in the policy section comes from the larger simulation.

## Collapsed forwarding

When several viewers miss the same object at once, the edge sends one request to the origin and every other request waits for that fill (collapsed forwarding, as CDNs do). Waiting responses carry `Cache-Status: edge; fwd=uri-miss; collapsed` ([RFC 9211](https://www.rfc-editor.org/rfc/rfc9211)), and their log lines name the fill in `fill_request_id`.

- The fill is detached from every client and has its own 30-second timeout. A viewer that leaves does not cancel it for the others, and the body is still stored.
- The body is stored before the fill is released, so a later miss finds it in the cache.
- Origin failures are shared: every waiter gets the same 502 (or 504 after the timeout), and the next miss tries again.
- A client that disconnects is logged as `499`, not as an origin error.
- Range, HEAD and `X-Cache-Mode: bypass` requests never join a fill. An over-capacity 200 streams to the request that started the fill, and the others fetch it on their own.
- `COALESCE=off` gives every miss its own origin request, for comparison.

## Experiments

Each experiment runs in its own Compose project and port, so the demo stack is not touched. The origin container adds a `netem` delay (and optional loss) to its outgoing traffic only, so requests and ACKs from the edge are not delayed and the edge–origin RTT equals the delay.

```sh
python3 experiments/collapse/run.py --out results/collapse-loss0 --viewers 1 10 50 --reps 10
python3 experiments/collapse/analyze.py results/collapse-loss0 --figure collapse.png
python3 experiments/tcp/run.py --out results/tcp-loss0 --reps 20
python3 experiments/tcp/analyze.py results/tcp-loss0
```

### Collapsed forwarding with N viewers starting together

For each repetition the edge restarts with an empty cache, and N viewers request the playlist, init segment and the first two media segments on their own keep-alive connections at the same instant. RTT 80 ms, 10 repetitions per cell, all 120 bursts succeeded. Times run from each viewer's first request to the end of `segment-000`. [Summary](results/collapse-loss0.json) · [1% loss](results/collapse-loss1.json)

| Origin loss | Viewers | Origin requests, off → on | Origin bytes | Median | p95 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 0% | 1 | 4 → 4 | 1.57 → 1.57 MB | 832 → 837 ms | 895 → 842 ms |
| 0% | 10 | 36.5 → 4 | 12.9 → 1.57 MB | 921 → 863 ms | 1,053 → 880 ms |
| 0% | 50 | 160 → 4 | 46.4 → 1.57 MB | 1,561 → 977 ms | 3,378 → 990 ms |
| 1% | 50 | 157 → 4 | 44.4 → 1.57 MB | 1,796 → 1,449 ms | 4,518 → 5,376 ms |

![Origin requests and p95 time to the first segment with and without collapsed forwarding](results/collapse.png)

Without collapsing, origin load grows with the audience (some late viewers hit objects that an earlier viewer had already stored, hence fewer than 4N requests). With it, a burst costs the same four requests at any size. At 0% loss and 50 viewers, the slowest viewer in a burst finished 2.5–3.0 s sooner (95% bootstrap interval over repetitions).

With 1% loss the medians still improve, but the p95 does not. All waiters share one TCP transfer, so when that transfer waits for a retransmission timeout, every viewer waits with it (fate sharing). Ten repetitions are too few to estimate this tail; it is the next measurement to repeat.

### What a miss costs in TCP terms

A miss for `segment-000` (572,116 B, 396 segments of 1,448 B) makes the edge fetch it over its single connection to the origin. The experiment recreates the edge each time and prepares that connection in one of five states, then measures the edge's origin fill time (`fill_ms`), the sender's state with `ss -tin`, and the first repetitions with `tcpdump` at the origin. RTT 80 ms, CUBIC, Linux default buffers. [Summaries](results/)

A cwnd-only slow-start model predicts the fill time from the window W0 the response starts with: it needs the smallest k with W0·(2^k − 1) ≥ 396 round trips, plus one for a new connection's handshake.

| Connection state before the miss | W0 (segments) | Model | Measured median [range] | n |
| --- | ---: | ---: | ---: | ---: |
| New connection (handshake + slow start) | 10 | 560 ms | 699 [574, 744] ms | 20 |
| Reused, carried only the 1 kB playlist | 10 | 480 ms | 577 [489, 589] ms | 20 |
| Reused, just carried an 855 kB segment | ≈542 | 80 ms | 165 [82, 290] ms | 20 |
| Same, then 1 s idle, `tcp_slow_start_after_idle=1` (default) | restart | 480 ms | 425 [415, 515] ms | 20 |
| Same, then 1 s idle, `tcp_slow_start_after_idle=0` | ≈548 | 80 ms | 168 [89, 180] ms | 12 |

![Segments per round trip from tcpdump, and measured fill time against the slow-start model](results/tcp.png)

- **Slow start is visible round by round.** After an idle restart the origin sent 9, 20, 40, 80, 160 and 219 segments in successive round trips, the IW10 doubling, and the last byte arrived after six round trips (506 ms).
- **Flow control caps the same rounds.** On a new or barely used connection the fourth round stopped at 68 segments (≈98 kB) instead of 80, because the edge's receive window had not grown yet. The response then needs one more round trip than the cwnd model. Linux on the origin reported the connection as receive-window-limited for 37–42% of its sending time (`rwnd_limited` in `ss`). The usable window is min(cwnd, rwnd), not cwnd alone.
- **A warm connection removes most of the cost.** After an 855 kB transfer the cwnd was ≈540 segments, more than the whole object, and the miss took two round trips (165 ms) instead of seven. The remaining round trip again comes from the receive window.
- **Idle time throws the warm window away.** With the Linux default, 1 s of idle shrank the window back toward the initial window and the miss took 425 ms; with the restart disabled it stayed at 168 ms. For an edge that fetches segments every few seconds per stream, keeping origin connections warm is worth about 250 ms per miss on this path.
- **Loss turns a miss into a tail.** With 1% loss on the origin's outgoing traffic the median miss on a new connection rose from 699 to 1,278 ms and on a warm one from 165 to 635 ms, and the p95 of both reached about 2.9 s. After the losses the cwnd ended at 47–67 segments instead of ≈540 (CUBIC's multiplicative decrease), so the next miss on that connection starts from a smaller window too.

These are single-path container measurements: the real edge–origin path in the demo crosses the internet and its loss and receive windows differ.

### Which policy keeps startup fast: a trace-driven comparison

`go run . simulate` replays a synthetic request trace through the edge's own `byteCache` and `startupSegment` routing, so the LRU variants make exactly the hits and evictions the server would make (`sim_test.go` checks this). The aging LFU is a simulation-only control.

- **Workload.** 100 clips of 30 segments whose sizes are drawn from the two encoded clips (345–1,099 kB per segment). Sessions arrive as a Poisson process and pick a clip by Zipf popularity; the ranking is reshuffled halfway through. A quarter of sessions leave within three segments, 30% watch to the end. 4,000 sessions per seed, the first 20% excluded as warm-up, 30 seeds per cell.
- **Policies.** `lru` (one pool), `startup-reserved` (the server's policy: segments 0–1 in a quarter of the capacity), `startup+init-reserved` (the playlist and `init.mp4` join that pool), and an aging LFU (counts halved every 2,000 requests).
- **Delay model.** A startup miss costs what the TCP experiment measured at 80 ms RTT on a reused connection: 80 ms for the playlist or init file and 577 ms for `segment-000`, with init and segment 0 fetched in parallel.

![Sessions with no startup miss and byte hit ratio per policy and cache size](results/sim-policies.png)

Paired against LRU on the same traces, 32 MiB, Zipf s = 1.0 (mean, 95% bootstrap interval over seeds):

| Policy | Sessions with no startup miss | Byte hit ratio | Modelled startup delay |
| --- | ---: | ---: | ---: |
| startup-reserved | −1.9 pp [−2.0, −1.8] | +0.4 pp | −48 ms [−50, −46] |
| startup+init-reserved | +10.0 pp [9.7, 10.4] | +0.4 pp | −67 ms [−69, −64] |
| aging LFU | +20.0 pp [19.0, 20.9] | +10.6 pp | −132 ms [−137, −127] |

- **The segment-only reservation helps the first segment but hurts the small objects.** It cuts the modelled delay, yet fewer sessions get a fully cached start than with plain LRU, because the playlist and init file compete for the smaller main pool and get evicted. The opt-in playlist and init reservation improved this result at every size and Zipf exponent tested. [Simulation summary](results/sim-summary.md)
- **When the catalog is ~60 times the cache, frequency beats recency.** Long sequential viewing pushes popular startup objects out of an LRU; the aging LFU keeps them and roughly doubles the byte hit ratio at 16–32 MiB. The advantage shrinks as the cache grows (64 MiB) or popularity concentrates (s = 1.2).
- **Limits.** These are simulations with a modelled delay. A scaled trace now verifies HTTP-level HIT/MISS agreement for all three server policies. The larger workload and a browser timing comparison of the experimental policy remain separate experiments.
