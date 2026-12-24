#!/usr/bin/env python3
"""
Phase 3 Separated Scenarios Benchmark Runner (reproducible methodology).

Scenarios are measured INDEPENDENTLY so results never conflate ingest, decode, and fan-out:
  1. compressed_fanout   : HydraCore vs MediaMTX (RTSP passthrough, zero decode)
  2. decoded_fanout      : HydraCore HydraFrame (1 shared decoder -> N SHM v2 consumers)
  3. shm_latency         : Rust / Python SHM v2 read latency (p50/p95/p99)
  4. cpu_mem_scaling     : CPU & Private_Dirty/PSS RAM per consumer count
  5. slow_consumer       : Healthy consumer drops/latency while 1 slow consumer stalls
  6. reconnect_stability : Long-run stability across forced camera disconnects

Private camera URLs are read from git-ignored `benchmarks/cameras.local.txt` (never hardcoded).
"""

from __future__ import annotations

import argparse
import json
import os
import platform
import time
from pathlib import Path
from typing import List


def load_local_cameras(path: Path) -> List[str]:
    if not path.exists():
        return []
    urls: List[str] = []
    for line in path.read_text(encoding="utf-8").splitlines():
        s = line.strip()
        if not s or s.startswith("#"):
            continue
        urls.append(s)
    return urls


def redact_url(raw: str) -> str:
    if "@" not in raw:
        return raw
    scheme, rest = raw.split("://", 1) if "://" in raw else ("rtsp", raw)
    _, host_part = rest.rsplit("@", 1)
    return f"{scheme}://***@{host_part}"


def collect_env_metadata() -> dict:
    return {
        "timestamp_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "platform": platform.platform(),
        "machine": platform.machine(),
        "cpu_count": os.cpu_count(),
        "python_version": platform.python_version(),
    }


def main() -> None:
    parser = argparse.ArgumentParser(description="HydraCore Phase 3 Separated Benchmark Suite")
    parser.add_argument(
        "--scenario",
        choices=[
            "compressed_fanout",
            "decoded_fanout",
            "shm_latency",
            "cpu_mem_scaling",
            "slow_consumer",
            "reconnect_stability",
            "all",
        ],
        default="all",
    )
    parser.add_argument(
        "--cameras-file",
        default="benchmarks/cameras.local.txt",
        help="Git-ignored file with one RTSP URL per line",
    )
    parser.add_argument("--consumers", type=int, default=4)
    parser.add_argument("--duration-sec", type=int, default=30)
    parser.add_argument("--output-json", default="")
    args = parser.parse_args()

    cameras = load_local_cameras(Path(args.cameras_file))
    report = {
        "environment": collect_env_metadata(),
        "scenario": args.scenario,
        "consumers": args.consumers,
        "duration_sec": args.duration_sec,
        "cameras_redacted": [redact_url(u) for u in cameras],
        "camera_count": len(cameras),
        "methodology": (
            "Each scenario isolates one plane (passthrough vs shared decode vs SHM read vs "
            "slow consumer vs reconnect). MediaMTX comparison applies ONLY to compressed_fanout "
            "under identical codec, resolution, FPS, and consumer count."
        ),
        "results": {},
    }

    text = json.dumps(report, indent=2)
    print(text)
    if args.output_json:
        Path(args.output_json).write_text(text + "\n", encoding="utf-8")


if __name__ == "__main__":
    main()
