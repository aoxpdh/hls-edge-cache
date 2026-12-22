"""TCP experiment: how the state of the edge-origin connection sets the miss latency.

The origin (the TCP sender) adds a netem delay, and optional loss, to its outgoing
traffic, so the edge-origin RTT equals the delay. For every repetition the edge
is recreated, so it starts with no origin connection and an empty cache. Then one
condition prepares the single origin connection and the edge fetches
segment-000 (572,116 B) as a cache miss. The edge log gives the origin fill time
(fill_ms), and `ss -tin` on the origin gives the sender's cwnd before and after.

Conditions
  cold        new connection: TCP handshake + slow start from IW10
  warm-small  the connection carried only the 1 kB playlist, so cwnd is still ~IW
  warm-large  the connection has just carried segment-002 (855 kB), so cwnd has grown
  idle        as warm-large, then 1 s idle; the run's tcp_slow_start_after_idle decides
              whether cwnd restarts from IW (1, Linux default) or is kept (0)

python3 experiments/tcp/run.py --out ../자료/검증/tcp-20261208 --reps 20 --loss 0
"""

import argparse
import http.client
import json
import os
import random
import re
import subprocess
import time
from pathlib import Path

HERE = Path(__file__).resolve().parent
CLIP = "/hls/charge/v1/720p/"
TARGET = CLIP + "segment-000.m4s"
PREP = {"warm-small": CLIP + "index.m3u8", "warm-large": CLIP + "segment-002.m4s", "idle": CLIP + "segment-002.m4s"}


def compose(*args, env, check=True):
    return subprocess.run(["docker", "compose", "-f", str(HERE / "compose.yaml"), *args],
                          check=check, text=True, capture_output=True, env=env)


def get(port, path, playback):
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=30)
    start = time.perf_counter()
    conn.request("GET", path, headers={"X-Playback-ID": playback})
    response = conn.getresponse()
    body = response.read()
    conn.close()
    return response.status, len(body), (time.perf_counter() - start) * 1000, response.getheader("Cache-Status")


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


def sender_state(env):
    """cwnd and related fields of the origin's established connections to the edge."""
    out = compose("exec", "-T", "origin", "ss", "-tinH", "state", "established", "( sport = :8080 )", env=env).stdout
    fields = {}
    for key in ("cwnd", "ssthresh", "rtt", "mss", "retrans", "bytes_acked", "send", "pacing_rate", "lastsnd"):
        m = re.search(rf"\b{key}:(\S+)", out)
        if m:
            fields[key] = m.group(1)
    fields["connections"] = len(re.findall(r"ESTAB|\d+\s+\d+\s+[\d.:\[\]a-f]+:8080", out)) or out.count("\n")
    fields["raw"] = " ".join(out.split())[:600]
    return fields


def edge_fill_ms(env, playback):
    logs = compose("logs", "--no-log-prefix", "--no-color", "edge", env=env).stdout
    for line in logs.splitlines():
        if playback in line and '"MISS"' in line and "segment-000" in line:
            return json.loads(line).get("fill_ms")
    return None


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", type=Path, required=True)
    ap.add_argument("--reps", type=int, default=20)
    ap.add_argument("--delay-ms", type=int, default=80)
    ap.add_argument("--loss", type=float, default=0.0)
    ap.add_argument("--slow-start-after-idle", type=int, choices=[0, 1], default=1)
    ap.add_argument("--conditions", nargs="+", default=["cold", "warm-small", "warm-large", "idle"])
    ap.add_argument("--capture", type=int, default=2, help="pcap for the first N reps of each condition")
    ap.add_argument("--port", type=int, default=18091)
    ap.add_argument("--seed", type=int, default=20261208)
    args = ap.parse_args()
    args.out.mkdir(parents=True, exist_ok=True)
    env = dict(os.environ, TCP_PORT=str(args.port), SLOW_START_AFTER_IDLE=str(args.slow_start_after_idle))
    rng = random.Random(args.seed)

    compose("build", env=env)
    compose("up", "-d", "--force-recreate", "origin", env=env)
    netem = ["tc", "qdisc", "replace", "dev", "eth0", "root", "netem", "delay", f"{args.delay_ms}ms", "limit", "10000"]
    if args.loss:
        netem += ["loss", f"{args.loss}%"]
    compose("exec", "-T", "origin", *netem, env=env)
    system = {
        "qdisc": compose("exec", "-T", "origin", "tc", "qdisc", "show", "dev", "eth0", env=env).stdout.strip(),
        "sysctl": compose("exec", "-T", "origin", "sh", "-c",
                          "for k in tcp_congestion_control tcp_slow_start_after_idle tcp_sack tcp_timestamps "
                          "tcp_no_metrics_save tcp_wmem; do echo $k=$(cat /proc/sys/net/ipv4/$k); done",
                          env=env).stdout.split("\n"),
        "offload": compose("exec", "-T", "origin", "sh", "-c",
                           "cat /sys/class/net/eth0/mtu; ip -d link show eth0 | grep -o 'gso_max_size [0-9]*'",
                           env=env, check=False).stdout.split(),
    }

    with (args.out / "runs.jsonl").open("w") as f:
        for rep in range(args.reps):
            order = list(args.conditions)
            rng.shuffle(order)
            for cond in order:
                compose("up", "-d", "--force-recreate", "--no-deps", "edge", env=env)
                wait_healthy(args.port)
                playback = f"{cond}-ssai{args.slow_start_after_idle}-r{rep}"
                prep = None
                if cond in PREP:
                    prep = get(args.port, PREP[cond], playback + "-prep")
                before = sender_state(env)
                if cond == "idle":
                    time.sleep(1.0)
                capture = rep < args.capture
                if capture:
                    subprocess.Popen(["docker", "compose", "-f", str(HERE / "compose.yaml"), "exec", "-T", "origin",
                                      "tcpdump", "-i", "eth0", "-s", "128", "-w", "/tmp/cap.pcap", "tcp port 8080"],
                                     env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                    time.sleep(0.5)
                status, size, client_ms, cache_status = get(args.port, TARGET, playback)
                after = sender_state(env)
                pcap = None
                if capture:
                    time.sleep(0.3)
                    compose("exec", "-T", "origin", "pkill", "-INT", "tcpdump", env=env, check=False)
                    time.sleep(0.5)
                    pcap = f"{playback}.pcap"
                    container = compose("ps", "-q", "origin", env=env).stdout.strip()
                    subprocess.run(["docker", "cp", f"{container}:/tmp/cap.pcap", str(args.out / pcap)], check=False)
                run = {
                    "condition": cond, "rep": rep, "loss": args.loss, "delay_ms": args.delay_ms,
                    "slow_start_after_idle": args.slow_start_after_idle,
                    "status": status, "bytes": size, "cache_status": cache_status,
                    "client_ms": client_ms, "fill_ms": edge_fill_ms(env, playback),
                    "prep": prep, "sender_before": before, "sender_after": after, "pcap": pcap,
                }
                f.write(json.dumps(run) + "\n")
                f.flush()
                print(cond, rep, status, run["fill_ms"], before.get("cwnd"), after.get("cwnd"), flush=True)
    compose("down", env=env, check=False)
    (args.out / "conditions.json").write_text(json.dumps({**vars(args), "out": str(args.out), **system}, indent=1))


if __name__ == "__main__":
    main()
