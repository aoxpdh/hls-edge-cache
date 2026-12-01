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

Open `http://127.0.0.1:8080/` in Chrome. Choose **원본에서 재생** (play from origin) or **캐시에서 재생** (play from cache). The origin button forwards playback requests to the origin through the edge. The cache button first warms the demo clip at the edge. The cards show the median and observed range of first-frame times, plus the forwarded response count from the latest successful attempt. Both routes start timing after MediaSource is attached, immediately before the playlist request. The cache route warms the clip before timing. Browsers without the video frame callback display an approximation. Open **측정 정보** for the playback ID. Browser automation can read `window.playbackResult` for the current `playbackId`, `firstFrameMs`, and `error`.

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
