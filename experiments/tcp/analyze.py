"""Compare measured origin fill times with a slow-start model, and read the captures.

Model (no loss): the sender starts the response with congestion window W0 segments
and doubles it every round trip (slow start, ABC with delayed ACKs). A response of
S bytes needs the smallest k with W0 * (2^k - 1) >= ceil(S / MSS) rounds; the last
byte reaches the edge k RTTs after the request leaves it. A new connection adds one
RTT for the handshake. W0 is IW10 for a new or idle-restarted connection, and the
cwnd that `ss` reported just before the request for a warm one.

python3 experiments/tcp/analyze.py <run dir> [<run dir> ...]
"""

import argparse
import json
import math
import statistics
import subprocess
from pathlib import Path

MSS = 1448
IW = 10


def rounds(size, w0):
    segments = math.ceil(size / MSS)
    k = 1
    while w0 * (2 ** k - 1) < segments:
        k += 1
    return k


def predict(run):
    rtt = run["delay_ms"]
    cwnd = run["sender_before"].get("cwnd")
    if run["condition"] == "cold":
        return (1 + rounds(run["bytes"], IW)) * rtt, IW
    if run["condition"] == "idle" and run["slow_start_after_idle"] == 1:
        return rounds(run["bytes"], IW) * rtt, IW
    w0 = int(cwnd) if cwnd else IW
    return rounds(run["bytes"], w0) * rtt, w0


def pcap_rounds(path, rtt_ms):
    """Bytes the origin sent for segment-000, grouped into round trips."""
    fields = ["frame.time_relative", "tcp.stream", "tcp.srcport", "tcp.len",
              "tcp.analysis.retransmission", "tcp.flags.syn", "http.request.uri"]
    out = subprocess.run(["tshark", "-r", str(path), "-T", "fields", "-E", "separator=\t",
                          *sum((["-e", f] for f in fields), [])],
                         capture_output=True, text=True).stdout
    rows = [line.split("\t") for line in out.splitlines()]
    target = next((r for r in rows if len(r) > 6 and "segment-000" in r[6]), None)
    if not target:
        return None
    stream, t0 = target[1], float(target[0])
    syn = any(r[1] == stream and r[5] == "1" for r in rows if len(r) > 5)
    data = [(float(r[0]), int(r[3] or 0), bool(r[4])) for r in rows
            if len(r) > 4 and r[1] == stream and r[2] == "8080" and float(r[0]) >= t0 and (r[3] or "0") != "0"]
    groups, last = [], None
    for t, n, retrans in data:
        if last is None or t - last > rtt_ms / 2000:
            groups.append({"start_ms": round((t - t0) * 1000, 1), "bytes": 0, "retrans": 0})
        groups[-1]["bytes"] += n
        groups[-1]["retrans"] += retrans
        last = t
    for g in groups:
        g["segments"] = round(g["bytes"] / MSS)
    return {"new_connection": syn, "rounds": groups,
            "last_byte_ms": round((data[-1][0] - t0) * 1000, 1) if data else None,
            "retransmissions": sum(r for _, _, r in data)}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("dirs", nargs="+", type=Path)
    args = ap.parse_args()
    for d in args.dirs:
        runs = [json.loads(l) for l in (d / "runs.jsonl").read_text().splitlines() if l.strip()]
        summary = {"rows": [], "captures": {}}
        ssai = runs[0]["slow_start_after_idle"]
        print(f"\n== {d.name}  RTT {runs[0]['delay_ms']} ms, loss {runs[0]['loss']}%, tcp_slow_start_after_idle={ssai}")
        print("condition   | n  | W0 model | predicted ms | fill ms median [min, max] | p95 | cwnd before → after (median)")
        for cond in ["cold", "warm-small", "warm-large", "idle"]:
            sel = [r for r in runs if r["condition"] == cond and r["fill_ms"] is not None]
            if not sel:
                continue
            fills = sorted(r["fill_ms"] for r in sel)
            preds = [predict(r) for r in sel]
            pred = statistics.median(p for p, _ in preds)
            w0 = statistics.median(w for _, w in preds)
            cb = [int(r["sender_before"]["cwnd"]) for r in sel if r["sender_before"].get("cwnd")]
            ca = [int(r["sender_after"]["cwnd"]) for r in sel if r["sender_after"].get("cwnd")]
            p95 = fills[min(len(fills) - 1, round(0.95 * (len(fills) - 1)))]
            row = {"condition": cond, "n": len(sel), "w0_model": w0, "predicted_ms": pred,
                   "fill_ms_median": statistics.median(fills), "fill_ms_min": fills[0], "fill_ms_max": fills[-1],
                   "fill_ms_p95": p95, "abs_error_median_ms": statistics.median(abs(r["fill_ms"] - p) for r, (p, _) in zip(sel, preds)),
                   "cwnd_before_median": statistics.median(cb) if cb else None,
                   "cwnd_after_median": statistics.median(ca) if ca else None}
            summary["rows"].append(row)
            print(f"{cond:<11} | {len(sel):<2} | {w0:<8} | {pred:12.0f} | {row['fill_ms_median']:6.0f} [{fills[0]:.0f}, {fills[-1]:.0f}] | "
                  f"{p95:4.0f} | {row['cwnd_before_median']} → {row['cwnd_after_median']}")
        for r in runs:
            if r.get("pcap") and (d / r["pcap"]).exists():
                summary["captures"][r["pcap"]] = pcap_rounds(d / r["pcap"], r["delay_ms"])
        for name, cap in summary["captures"].items():
            if cap:
                segs = " ".join(str(g["segments"]) + ("*" if g["retrans"] else "") for g in cap["rounds"])
                print(f"  {name}: new conn={cap['new_connection']} rounds(segments)= {segs} | last byte {cap['last_byte_ms']} ms | retrans {cap['retransmissions']}")
        (d / "summary.json").write_text(json.dumps(summary, indent=1))


if __name__ == "__main__":
    main()
