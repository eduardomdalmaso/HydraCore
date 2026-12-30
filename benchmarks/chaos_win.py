#!/usr/bin/env python3
"""Cross-platform chaos & recovery suite: MediaMTX vs HydraCore."""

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


def run_suite(backend: str, cmd: list[str], port: int, path: str, ff: Path, hold: float) -> dict:
    url = f"rtsp://127.0.0.1:{port}/{path}"
    srv = r1 = r2 = r3 = r4 = None
    kill_ok = reconn_ok = restart_ok = False
    restart_ms = -1.0
    try:
        srv = subprocess.Popen(cmd, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        if not bc.wait_for_port("127.0.0.1", port):
            raise RuntimeError(f"{backend} failed to open port {port}")
        time.sleep(1.5)

        r1, r2 = bc.start_rtsp_reader(ff, url), bc.start_rtsp_reader(ff, url)
        time.sleep(hold)
        if r1.poll() is None and r2.poll() is None:
            bc.stop_procs([r1], kill_immediately=True)
            time.sleep(hold)
            kill_ok = srv.poll() is None and r2.poll() is None

        r3 = bc.start_rtsp_reader(ff, url)
        time.sleep(hold)
        reconn_ok = srv.poll() is None and r3.poll() is None

        bc.stop_procs([r2, r3, srv], kill_immediately=True)
        t0 = time.monotonic()
        srv = subprocess.Popen(cmd, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        if bc.wait_for_port("127.0.0.1", port):
            time.sleep(1.5)
            r4 = bc.start_rtsp_reader(ff, url)
            time.sleep(hold)
            restart_ms = round((time.monotonic() - t0) * 1000.0, 1)
            restart_ok = srv.poll() is None and r4.poll() is None
    finally:
        bc.stop_procs([r1, r2, r3, r4, srv], kill_immediately=True)

    return {
        "hold_sec": hold,
        "kill_reader_ok": kill_ok,
        "reconnect_after_kill_ok": reconn_ok,
        "restart_server_ok": restart_ok,
        "restart_recovery_ms": restart_ms,
        "all_passed": kill_ok and reconn_ok and restart_ok,
    }


def main() -> int:
    p = argparse.ArgumentParser()
    p.add_argument("--cameras", default=str(cfg.CAMERAS_FILE))
    p.add_argument("--db", default=str(cfg.DB_PATH))
    p.add_argument("--hydra-bin", default=None)
    p.add_argument("--mediamtx-bin", default=None)
    p.add_argument("--ffmpeg-bin", default=None)
    p.add_argument("--duration", type=float, default=cfg.DEFAULTS.chaos_hold_sec)
    args = p.parse_args()

    urls = bc.load_urls(Path(args.cameras))
    ff = bc.find_binary(cfg.FFMPEG_BIN_NAME, args.ffmpeg_bin)
    mtx = bc.find_binary(cfg.MEDIAMTX_BIN_NAME, args.mediamtx_bin)
    hy = bc.find_binary(cfg.HYDRA_BIN_NAME, args.hydra_bin)
    if not urls or not ff or not mtx or not hy:
        print("[ERROR] Missing camera URL or required binary.")
        return 1

    tmp = Path(tempfile.mkdtemp(prefix="hydra_chaos_"))
    mtx_cfg = bc.write_mediamtx_config(tmp / "mediamtx.yml", cfg.MEDIAMTX_RTSP_PORT, {"cam_chaos": urls[0]})
    results = []
    try:
        suites = [
            ("mediamtx", [str(mtx), str(mtx_cfg)], cfg.MEDIAMTX_RTSP_PORT),
            ("hydracore", [str(hy), "relay", "--source", urls[0], "--id", "cam_chaos", "--port", str(cfg.HYDRA_RELAY_PORT)], cfg.HYDRA_RELAY_PORT),
        ]
        for backend, cmd, port in suites:
            print(f"[Chaos] {backend} (hold={args.duration}s)...")
            res = run_suite(backend, cmd, port, "cam_chaos", ff, args.duration)
            rid = bc.save_run(Path(args.db), f"chaos_{cfg.OS_TAG}", f"{backend}_chaos_{cfg.OS_TAG}_{int(args.duration)}s", backend, 2, args.duration, res)
            results.append((backend, rid, res))
    finally:
        shutil.rmtree(tmp, ignore_errors=True)

    print("\n| Backend | `run_id` | Kill Reader | Reconexão | Restart | Recovery (ms) | Geral |")
    print("| :--- | :---: | :---: | :---: | :---: | :---: | :---: |")
    yn = lambda b: "PASS" if b else "FAIL"
    for b, rid, r in results:
        print(f"| **{b}** | `{rid}` | {yn(r['kill_reader_ok'])} | {yn(r['reconnect_after_kill_ok'])} | {yn(r['restart_server_ok'])} | `{r['restart_recovery_ms']}` | **`{yn(r['all_passed'])}`** |")
    return 0 if all(r["all_passed"] for _, _, r in results) else 1


if __name__ == "__main__":
    raise SystemExit(main())
