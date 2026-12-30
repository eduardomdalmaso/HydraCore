#!/usr/bin/env python3
"""Cross-platform single-process multi-stream benchmark: MediaMTX vs HydraCore relay-multi."""

from __future__ import annotations

import argparse
import shutil
import subprocess
import sys
import tempfile
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import bench_common as bc  # noqa: E402
import bench_config as cfg  # noqa: E402


def run_mediamtx(mtx: Path, urls: list[str], ff: Path, dur: float, tmp: Path) -> dict:
    paths = {f"s{i}": u for i, u in enumerate(urls, 1)}
    mtx_cfg = bc.write_mediamtx_config(tmp / "mediamtx_multi.yml", cfg.MEDIAMTX_RTSP_PORT, paths)
    srv = subprocess.Popen([str(mtx), str(mtx_cfg)], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    readers = []
    try:
        bc.wait_for_port("127.0.0.1", cfg.MEDIAMTX_RTSP_PORT)
        time.sleep(2.5)
        readers = [bc.start_rtsp_reader(ff, f"rtsp://127.0.0.1:{cfg.MEDIAMTX_RTSP_PORT}/s{i}") for i in range(1, len(urls) + 1)]
        time.sleep(2.0)
        stats = bc.sample_group_stats([srv.pid], dur)
        alive = sum(1 for r in readers if r.poll() is None)
        srv_alive = srv.poll() is None
    finally:
        bc.stop_procs(readers + [srv])
    return {"streams": len(urls), "process_count": 1, "alive_readers_end": alive, "valid": srv_alive and alive == len(urls), **stats}


def run_hydracore_multi(hy: Path, streams_file: Path, stream_count: int, ff: Path, dur: float) -> dict:
    port = cfg.HYDRA_RELAY_PORT
    srv = subprocess.Popen(
        [str(hy), "relay-multi", "--config", str(streams_file), "--port", str(port)],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    readers = []
    try:
        bc.wait_for_port("127.0.0.1", port)
        time.sleep(6.0)
        readers = [bc.start_rtsp_reader(ff, f"rtsp://127.0.0.1:{port}/s{i}") for i in range(1, stream_count + 1)]
        time.sleep(2.0)
        stats = bc.sample_group_stats([srv.pid], dur)
        alive = sum(1 for r in readers if r.poll() is None)
        srv_alive = srv.poll() is None
    finally:
        bc.stop_procs(readers + [srv])
    return {"streams": stream_count, "process_count": 1, "alive_readers_end": alive, "valid": srv_alive and alive == stream_count, **stats}


def main() -> int:
    p = argparse.ArgumentParser()
    p.add_argument("--streams", default=str(cfg.STREAMS_FILE))
    p.add_argument("--db", default=str(cfg.DB_PATH))
    p.add_argument("--hydra-bin", default=None)
    p.add_argument("--mediamtx-bin", default=None)
    p.add_argument("--ffmpeg-bin", default=None)
    p.add_argument("--duration", type=float, default=cfg.DEFAULTS.multistream_duration_sec)
    args = p.parse_args()

    streams_path = Path(args.streams)
    urls = bc.load_urls(streams_path)
    ff = bc.find_binary(cfg.FFMPEG_BIN_NAME, args.ffmpeg_bin)
    mtx = bc.find_binary(cfg.MEDIAMTX_BIN_NAME, args.mediamtx_bin)
    hy = bc.find_binary(cfg.HYDRA_BIN_NAME, args.hydra_bin)
    if not urls or not ff or not mtx or not hy:
        print("[ERROR] Missing streams or required binary.")
        return 1

    tmp = Path(tempfile.mkdtemp(prefix="hydra_multi_"))
    db = Path(args.db)
    try:
        r1 = run_mediamtx(mtx, urls, ff, args.duration, tmp)
        id1 = bc.save_run(db, f"multistream_{cfg.OS_TAG}", f"mediamtx_1proc_{len(urls)}s_{int(args.duration)}s", "mediamtx", len(urls), args.duration, r1)
        time.sleep(1.5)
        r2 = run_hydracore_multi(hy, streams_path, len(urls), ff, args.duration)
        id2 = bc.save_run(db, f"multistream_{cfg.OS_TAG}", f"hydracore_1proc_{len(urls)}s_{int(args.duration)}s", "hydracore_multi", len(urls), args.duration, r2)
    finally:
        shutil.rmtree(tmp, ignore_errors=True)

    print(f"\n| Backend | `run_id` | Processos | Readers | CPU média | RAM máx | Status |")
    print("| :--- | :---: | :---: | :---: | :---: | :---: | :---: |")
    for b, rid, r in (("mediamtx", id1, r1), ("hydracore_multi", id2, r2)):
        print(f"| **{b}** | `{rid}` | `{r['process_count']}` | `{r['alive_readers_end']}/{r['streams']}` | `{r['cpu_pct_avg']}%` | `{r['rss_mb_max']} MB` | **`{'PASS' if r['valid'] else 'FAIL'}`** |")
    return 0 if r1["valid"] and r2["valid"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
