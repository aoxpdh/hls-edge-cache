# HLS Edge Cache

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
```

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

For each repetition the edge restarts with an empty cache, and N viewers request the playlist, init segment and the first two media segments on their own keep-alive connections at the same instant. RTT 80 ms, 10 repetitions per cell, all 120 bursts succeeded. Times run from each viewer's first request to the end of `segment-000`. [Summary](docs/results/collapse-loss0.json) · [1% loss](docs/results/collapse-loss1.json)

| Origin loss | Viewers | Origin requests, off → on | Origin bytes | Median | p95 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 0% | 1 | 4 → 4 | 1.57 → 1.57 MB | 832 → 837 ms | 895 → 842 ms |
| 0% | 10 | 36.5 → 4 | 12.9 → 1.57 MB | 921 → 863 ms | 1,053 → 880 ms |
| 0% | 50 | 160 → 4 | 46.4 → 1.57 MB | 1,561 → 977 ms | 3,378 → 990 ms |
| 1% | 50 | 157 → 4 | 44.4 → 1.57 MB | 1,796 → 1,449 ms | 4,518 → 5,376 ms |

![Origin requests and p95 time to the first segment with and without collapsed forwarding](docs/results/collapse.png)

Without collapsing, origin load grows with the audience (some late viewers hit objects that an earlier viewer had already stored, hence fewer than 4N requests). With it, a burst costs the same four requests at any size. At 0% loss and 50 viewers, the slowest viewer in a burst finished 2.5–3.0 s sooner (95% bootstrap interval over repetitions).

With 1% loss the medians still improve, but the p95 does not. All waiters share one TCP transfer, so when that transfer waits for a retransmission timeout, every viewer waits with it (fate sharing). Ten repetitions are too few to estimate this tail; it is the next measurement to repeat.
