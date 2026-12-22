"""Collapsed forwarding experiment: N viewers start the same clip on a cold edge.

For each repetition the edge is recreated with an empty cache, the origin path has
a fixed netem delay (and optional loss) on the origin's outgoing traffic, and N
viewers start at the same instant. Each viewer fetches the startup objects in the
order a player needs them on its own keep-alive connection:
playlist -> init -> segment 0 -> segment 1.

Per repetition the script records every viewer's time to the end of segment 0 and
the origin's requests and bytes from its access log.

python3 experiments/collapse/run.py --out ../자료/검증/collapse-20261208 --viewers 1 10 50 --reps 10
"""

import argparse
import http.client
import json
import random
import statistics
import subprocess
import threading
import time
from datetime import datetime, timezone
from pathlib import Path

HERE = Path(__file__).resolve().parent
CLIP = "/hls/charge/v1/720p/"
STARTUP = ["index.m3u8", "init.mp4", "segment-000.m4s", "segment-001.m4s"]


def compose(*args, env=None, check=True):
    return subprocess.run(["docker", "compose", "-f", str(HERE / "compose.yaml"), *args],
                          check=check, text=True, capture_output=True, env=env)


def wait_healthy(port):
    for _ in range(100):
        try:
            c = http.client.HTTPConnection("127.0.0.1", port, timeout=2)
            c.request("GET", "/healthz")
            if c.getresponse().status == 200:
                return
        except OSError:
            pass
        time.sleep(0.1)
    raise RuntimeError("edge did not become healthy")


def viewer(port, playback, barrier, out, index):
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=60)
    times, statuses, sizes = {}, [], 0
    barrier.wait()
    start = time.perf_counter()
    try:
        for name in STARTUP:
            conn.request("GET", CLIP + name, headers={"X-Playback-ID": playback})
            response = conn.getresponse()
            body = response.read()
            statuses.append([name, response.status, response.getheader("Cache-Status")])
            sizes += len(body)
            times[name] = (time.perf_counter() - start) * 1000
    except OSError as exc:
        statuses.append(["error", str(exc), None])
    finally:
        conn.close()
    out[index] = {"playback": playback, "ms": times, "statuses": statuses, "bytes": sizes}


def origin_since(since):
    logs = compose("logs", "--no-log-prefix", "--no-color", "--since", since, "origin").stdout
    entries = []
    for line in logs.splitlines():
        line = line.strip()
        if line.startswith("{"):
            try:
                entries.append(json.loads(line))
            except json.JSONDecodeError:
                pass
    return [e for e in entries if e.get("path", "").startswith(CLIP)]


def run_once(port, mode, n, rep, env):
    compose("up", "-d", "--force-recreate", "--no-deps", "edge", env=env)
    wait_healthy(port)
    time.sleep(0.3)
    since = datetime.now(timezone.utc).isoformat()
    time.sleep(0.05)
    barrier = threading.Barrier(n)
    out = [None] * n
    threads = [threading.Thread(target=viewer, args=(port, f"{mode}-n{n}-r{rep}-v{i}", barrier, out, i))
               for i in range(n)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    time.sleep(1.0)  # let the origin log flush
    origin = origin_since(since)
    seg0 = [v["ms"].get("segment-000.m4s") for v in out]
    ok = all(len(v["ms"]) == len(STARTUP) and all(s[1] == 200 for s in v["statuses"]) for v in out)
    return {
        "mode": mode, "viewers": n, "rep": rep, "ok": ok,
        "origin_requests": len(origin),
        "origin_bytes": sum(e.get("bytes", 0) for e in origin),
        "origin_by_path": {p: sum(1 for e in origin if e["path"].endswith(p)) for p in STARTUP},
        "seg0_ms": seg0,
        "viewers_detail": out,
    }


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", type=Path, required=True)
    ap.add_argument("--viewers", type=int, nargs="+", default=[1, 10, 50])
    ap.add_argument("--reps", type=int, default=10)
    ap.add_argument("--delay-ms", type=int, default=80)
    ap.add_argument("--loss", type=float, default=0.0)
    ap.add_argument("--port", type=int, default=18090)
    ap.add_argument("--seed", type=int, default=20261208)
    args = ap.parse_args()
    args.out.mkdir(parents=True, exist_ok=True)
    rng = random.Random(args.seed)

    import os
    base = dict(os.environ, COLLAPSE_PORT=str(args.port))
    compose("build", env=base)
    compose("up", "-d", "origin", env=base)
    netem = ["tc", "qdisc", "replace", "dev", "eth0", "root", "netem", "delay", f"{args.delay_ms}ms"]
    if args.loss:
        netem += ["loss", f"{args.loss}%"]
    compose("exec", "-T", "origin", *netem, env=base)
    qdisc = compose("exec", "-T", "origin", "tc", "qdisc", "show", "dev", "eth0", env=base).stdout.strip()

    runs_path = args.out / "runs.jsonl"
    with runs_path.open("w") as f:
        for n in args.viewers:
            for rep in range(args.reps):
                modes = ["on", "off"]
                rng.shuffle(modes)  # alternate the order inside each block
                for mode in modes:
                    run = run_once(args.port, mode, n, rep, dict(base, COALESCE=mode))
                    run["netem"] = qdisc
                    f.write(json.dumps(run) + "\n")
                    f.flush()
                    print(mode, n, rep, run["ok"], run["origin_requests"], run["origin_bytes"],
                          round(statistics.median(x for x in run["seg0_ms"] if x is not None)), flush=True)
    compose("down", env=base, check=False)
    (args.out / "conditions.json").write_text(json.dumps({
        "delay_ms": args.delay_ms, "loss_percent": args.loss, "netem": qdisc,
        "viewers": args.viewers, "reps": args.reps, "seed": args.seed, "clip": CLIP, "startup_objects": STARTUP,
        "note": "netem applies to the origin's outgoing traffic only; requests and ACKs from the edge are not delayed",
    }, indent=1))


if __name__ == "__main__":
    main()
