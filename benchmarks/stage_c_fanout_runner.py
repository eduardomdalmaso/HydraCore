#!/usr/bin/env python3
"""
Stage C Runner — Compressed fan-out (1 ingest -> 1, 5, 10, 25 consumers + slow consumer isolation).
Uses HydraCore's real MediaSession + CompressedMediaHub via example `stage_c_fanout`.
Passes camera URL via env var HYDRA_STAGE_C_URL (never argv, never printed, never saved).
Verifies upstream RTSP TCP connection count externally via `ss -tnH`.
"""

from __future__ import annotations

import argparse
import json
import os
import subprocess
import threading
import time
import urllib.parse
from pathlib import Path
from typing import Dict, List, Optional


def load_cameras(path: Path) -> List[str]:
    return [
        line.strip()
        for line in path.read_text(encoding="utf-8").splitlines()
        if line.strip() and not line.strip().startswith("#")
    ]


def redact_url(raw: str) -> str:
    u = urllib.parse.urlparse(raw)
    host = u.hostname or ""
    if u.port:
        host = f"{host}:{u.port}"
    path = u.path + (f"?{u.query}" if u.query else "")
    return f"{u.scheme}://***@{host}{path}" if (u.username or u.password) else f"{u.scheme}://{host}{path}"


def read_smaps_rollup(pid: int) -> Dict[str, Optional[int]]:
    out: Dict[str, Optional[int]] = {"rss_kb": None, "pss_kb": None, "private_dirty_kb": None}
    try:
        for line in Path(f"/proc/{pid}/smaps_rollup").read_text(encoding="utf-8").splitlines():
            if line.startswith("Rss:"):
                out["rss_kb"] = int(line.split()[1])
            elif line.startswith("Pss:"):
                out["pss_kb"] = int(line.split()[1])
            elif line.startswith("Private_Dirty:"):
                out["private_dirty_kb"] = int(line.split()[1])
    except OSError:
        pass
    return out


def read_cpu_ticks(pid: int) -> Optional[int]:
    try:
        stat = Path(f"/proc/{pid}/stat").read_text(encoding="utf-8")
        fields = stat[stat.rfind(")") + 2 :].split()
        return int(fields[11]) + int(fields[12])  # utime + stime
    except (OSError, ValueError, IndexError):
        return None


def read_fd_count(pid: int) -> Optional[int]:
    try:
        return len(os.listdir(f"/proc/{pid}/fd"))
    except OSError:
        return None


def count_upstream_tcp_conns(port: int) -> int:
    try:
        proc = subprocess.run(
            ["ss", "-tnH", "state", "established", f"dport = :{port}"],
            capture_output=True,
            text=True,
            timeout=2,
        )
        return len([l for l in proc.stdout.splitlines() if l.strip()])
    except Exception:
        return -1


def run_scenario(
    name: str,
    cam_index: int,
    url: str,
    codec: str,
    binary: str,
    consumers: int,
    slow: bool,
    warmup_sec: float,
    measure_sec: float,
) -> Dict[str, object]:
    port = urllib.parse.urlparse(url).port or 554
    env = os.environ.copy()
    env["HYDRA_STAGE_C_URL"] = url

    cmd = [
        binary,
        "--codec", codec,
        "--consumers", str(consumers),
        "--warmup-sec", str(warmup_sec),
        "--measure-sec", str(measure_sec),
    ]
    if slow:
        cmd.append("--slow-consumer")

    print(f"[STAGE C] {name} | CAM {cam_index} ({codec}) | consumers={consumers} slow={slow}", flush=True)
    proc = subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env, text=True)

    clk_tck = os.sysconf(os.sysconf_names["SC_CLK_TCK"])
    measure_started = threading.Event()

    def watch_stderr() -> None:
        assert proc.stderr is not None
        for line in proc.stderr:
            if "STAGE_C_MEASURE_START" in line:
                measure_started.set()

    t_err = threading.Thread(target=watch_stderr, daemon=True)
    t_err.start()

    max_upstream_conns = 0
    mem_samples: List[Dict[str, Optional[int]]] = []
    fd_samples: List[int] = []
    cpu_t0: Optional[int] = None
    wall_t0: Optional[float] = None
    cpu_t1: Optional[int] = None
    wall_t1: Optional[float] = None

    while proc.poll() is None:
        now = time.monotonic()
        if measure_started.is_set() and cpu_t0 is None:
            cpu_t0 = read_cpu_ticks(proc.pid)
            wall_t0 = now
        if measure_started.is_set():
            c_ticks = read_cpu_ticks(proc.pid)
            if c_ticks is not None:
                cpu_t1 = c_ticks
                wall_t1 = now
            up = count_upstream_tcp_conns(port)
            if up > max_upstream_conns:
                max_upstream_conns = up
            mem_samples.append(read_smaps_rollup(proc.pid))
            fds = read_fd_count(proc.pid)
            if fds is not None:
                fd_samples.append(fds)
        time.sleep(2.0)

    stdout = proc.stdout.read() if proc.stdout else ""
    t_err.join(timeout=2)
    payload = json.loads(stdout.strip()) if stdout.strip() else {"error": f"rc={proc.returncode}"}

    cpu_pct = None
    if cpu_t0 is not None and cpu_t1 is not None and wall_t0 is not None and wall_t1 is not None and wall_t1 > wall_t0:
        cpu_pct = round(((cpu_t1 - cpu_t0) / clk_tck) / (wall_t1 - wall_t0) * 100.0, 2)

    rss_vals = [m["rss_kb"] for m in mem_samples if m["rss_kb"] is not None]
    pss_vals = [m["pss_kb"] for m in mem_samples if m["pss_kb"] is not None]
    pd_vals = [m["private_dirty_kb"] for m in mem_samples if m["private_dirty_kb"] is not None]

    result = {
        "scenario": name,
        "camera_index": cam_index,
        "url_redacted": redact_url(url),
        "upstream_tcp_conns_max_via_ss": max_upstream_conns,
        "cpu_pct_avg": cpu_pct,
        "rss_kb_max": max(rss_vals) if rss_vals else None,
        "pss_kb_max": max(pss_vals) if pss_vals else None,
        "private_dirty_kb_max": max(pd_vals) if pd_vals else None,
        "fd_count_min": min(fd_samples) if fd_samples else None,
        "fd_count_max": max(fd_samples) if fd_samples else None,
        "engine_report": payload,
    }
    print(
        f"[STAGE C] {name} DONE | upstream_ss={max_upstream_conns} "
        f"decoder={payload.get('decoder_active')} pub={payload.get('frames_published')} "
        f"fast_drops={payload.get('fast_drops_total')} slow_drops={payload.get('slow_drops_total')} "
        f"ratio={payload.get('fanout_ratio', 0):.2f}x cpu={cpu_pct}% "
        f"rss={result['rss_kb_max']}KB fd={result['fd_count_min']}-{result['fd_count_max']}",
        flush=True,
    )
    return result


def main() -> None:
    parser = argparse.ArgumentParser(description="Stage C Compressed Fan-Out Runner")
    parser.add_argument("--cameras-file", default="benchmarks/cameras.local.txt")
    parser.add_argument("--binary", default="target/release/examples/stage_c_fanout")
    parser.add_argument("--warmup-sec", type=float, default=5.0)
    parser.add_argument("--measure-sec", type=float, default=30.0)
    parser.add_argument("--output-json", default="benchmarks/stage_c_results.local.json")
    args = parser.parse_args()

    urls = load_cameras(Path(args.cameras_file))
    plan = [
        ("C1_CAM1_1c", 1, "h264", 1, False),
        ("C2_CAM1_5c", 1, "h264", 5, False),
        ("C3_CAM1_10c", 1, "h264", 10, False),
        ("C4_CAM1_25c", 1, "h264", 25, False),
        ("C5_CAM1_10c_slow", 1, "h264", 10, True),
        ("C4_CAM2_HEVC_25c", 2, "hevc", 25, False),
        ("C5_CAM2_HEVC_25c_slow", 2, "hevc", 25, True),
    ]

    results = []
    for name, cam_idx, codec, n_cons, slow in plan:
        results.append(
            run_scenario(
                name=name,
                cam_index=cam_idx,
                url=urls[cam_idx - 1],
                codec=codec,
                binary=args.binary,
                consumers=n_cons,
                slow=slow,
                warmup_sec=args.warmup_sec,
                measure_sec=args.measure_sec,
            )
        )

    out_path = Path(args.output_json)
    report = {
        "stage": "C_compressed_fanout",
        "timestamp_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "results": results,
    }
    out_path.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    os.chmod(out_path, 0o600)
    print(f"[STAGE C] Saved sanitized report to {out_path}", flush=True)


if __name__ == "__main__":
    main()
