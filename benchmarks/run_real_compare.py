#!/usr/bin/env python3
"""Apples-to-apples single-camera RTSP fan-out benchmark: MediaMTX vs HydraCore."""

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


def run_scenario(backend: str, cmd: list[str], port: int, path: str, ff: Path, c: int, dur: float, db: Path) -> dict:
    srv = subprocess.Popen(cmd, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    readers = []
    try:
        if not bc.wait_for_port("127.0.0.1", port):
            raise RuntimeError(f"{backend} failed to open port {port}")
        time.sleep(cfg.DEFAULTS.warmup_stream_sec)
        readers = [bc.start_rtsp_reader(ff, f"rtsp://127.0.0.1:{port}/{path}") for _ in range(c)]
        time.sleep(1.5)
        stats = bc.sample_group_stats([srv.pid], dur)
        alive = sum(1 for r in readers if r.poll() is None)
        srv_alive = srv.poll() is None
    finally:
        bc.stop_procs(readers + [srv])

    raw = {
        "valid": srv_alive and alive == c,
        "consumers": c,
        "alive_readers_end": alive,
        "server_alive_end": srv_alive,
        "duration_sec": dur,
        **stats,
    }
    rid = bc.save_run(db, f"real_cam_compare_{cfg.OS_TAG}", f"{backend}_real_{cfg.OS_TAG}_c{c}", backend, c, dur, raw)
    return {"id": rid, "backend": backend, **raw}


def main() -> int:
    p = argparse.ArgumentParser()
    p.add_argument("--cameras", default=str(cfg.CAMERAS_FILE))
    p.add_argument("--db", default=str(cfg.DB_PATH))
    p.add_argument("--hydra-bin", default=None)
    p.add_argument("--mediamtx-bin", default=None)
    p.add_argument("--ffmpeg-bin", default=None)
    p.add_argument("--consumers", default=",".join(map(str, cfg.DEFAULTS.fanout_consumers)))
    p.add_argument("--duration", type=float, default=cfg.DEFAULTS.real_compare_duration_sec)
    args = p.parse_args()

    urls = bc.load_urls(Path(args.cameras))
    ff = bc.find_binary(cfg.FFMPEG_BIN_NAME, args.ffmpeg_bin)
    mtx = bc.find_binary(cfg.MEDIAMTX_BIN_NAME, args.mediamtx_bin)
    hy = bc.find_binary(cfg.HYDRA_BIN_NAME, args.hydra_bin)
    if not urls or not ff or not mtx or not hy:
        print("[ERROR] Missing camera URL or required binary (ffmpeg / mediamtx / hydra-engine).")
        return 1

    cam_url, db = urls[0], Path(args.db)
    tmp = Path(tempfile.mkdtemp(prefix="hydra_real_cmp_"))
    mtx_cfg = bc.write_mediamtx_config(tmp / "mediamtx.yml", cfg.MEDIAMTX_RTSP_PORT, {"cam_real": cam_url})
    try:
        for c in [int(x) for x in args.consumers.split(",") if x.strip()]:
            r1 = run_scenario("mediamtx", [str(mtx), str(mtx_cfg)], cfg.MEDIAMTX_RTSP_PORT, "cam_real", ff, c, args.duration, db)
            print(f"[mediamtx]  c={c} id={r1['id']} valid={r1['valid']} readers={r1['alive_readers_end']}/{c} cpu={r1['cpu_pct_avg']}% rss={r1['rss_mb_max']}MB")
            time.sleep(1.0)
            hy_cmd = [str(hy), "relay", "--source", cam_url, "--id", "cam_real", "--port", str(cfg.HYDRA_RELAY_PORT)]
            r2 = run_scenario("hydracore", hy_cmd, cfg.HYDRA_RELAY_PORT, "cam_real", ff, c, args.duration, db)
            print(f"[hydracore] c={c} id={r2['id']} valid={r2['valid']} readers={r2['alive_readers_end']}/{c} cpu={r2['cpu_pct_avg']}% rss={r2['rss_mb_max']}MB")
    finally:
        shutil.rmtree(tmp, ignore_errors=True)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
