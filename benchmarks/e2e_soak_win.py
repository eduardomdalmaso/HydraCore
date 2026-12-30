#!/usr/bin/env python3
"""Cross-platform E2E & leak soak test: Camera -> relay -> FFmpeg -> SHM ingest -> Python."""

from __future__ import annotations

import argparse
import os
import subprocess
import sys
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT / "sdk" / "python"))
sys.path.insert(0, str(Path(__file__).resolve().parent))

import bench_common as bc  # noqa: E402
import bench_config as cfg  # noqa: E402
from hydrastream.reader import StreamConsumer  # noqa: E402


def main() -> int:
    p = argparse.ArgumentParser()
    p.add_argument("--cameras", default=str(cfg.CAMERAS_FILE))
    p.add_argument("--db", default=str(cfg.DB_PATH))
    p.add_argument("--hydra-bin", default=None)
    p.add_argument("--ffmpeg-bin", default=None)
    p.add_argument("--stream-id", default="e2e_soak")
    p.add_argument("--duration", type=float, default=cfg.DEFAULTS.soak_duration_sec)
    p.add_argument("--interval", type=float, default=cfg.DEFAULTS.soak_sample_interval_sec)
    args = p.parse_args()

    urls = bc.load_urls(Path(args.cameras))
    ff = bc.find_binary(cfg.FFMPEG_BIN_NAME, args.ffmpeg_bin)
    hy = bc.find_binary(cfg.HYDRA_BIN_NAME, args.hydra_bin)
    if not urls or not ff or not hy:
        print("[ERROR] Missing camera URL or required binary.")
        return 1

    w, h, slots = cfg.DEFAULTS.e2e_width, cfg.DEFAULTS.e2e_height, cfg.DEFAULTS.e2e_slots
    expected_bytes = w * h * 3
    relay = ingest = ffp = consumer = None
    samples, frames, bad = [], 0, 0
    try:
        relay = subprocess.Popen([str(hy), "relay", "--source", urls[0], "--id", args.stream_id, "--port", str(cfg.HYDRA_RELAY_PORT)], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        if not bc.wait_for_port("127.0.0.1", cfg.HYDRA_RELAY_PORT):
            raise RuntimeError("relay port did not open")
        time.sleep(cfg.DEFAULTS.warmup_stream_sec)

        ingest = subprocess.Popen([str(hy), "ingest", "--id", args.stream_id, "--width", str(w), "--height", str(h), "--format", "1", "--slots", str(slots)], stdin=subprocess.PIPE, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        ffp = subprocess.Popen([str(ff), "-loglevel", "error", "-rtsp_transport", "tcp", "-i", f"rtsp://127.0.0.1:{cfg.HYDRA_RELAY_PORT}/{args.stream_id}", "-an", "-sn", "-vf", f"scale={w}:{h}", "-pix_fmt", "rgb24", "-f", "rawvideo", "pipe:1"], stdout=ingest.stdin, stderr=subprocess.DEVNULL)
        if ingest.stdin:
            ingest.stdin.close()

        if not bc.wait_for_shm_magic(args.stream_id):
            raise RuntimeError("SHM buffer magic header not ready")
        consumer = StreamConsumer(args.stream_id)

        ps_r = bc.psutil.Process(relay.pid) if bc.psutil else None
        ps_i = bc.psutil.Process(ingest.pid) if bc.psutil else None
        ps_p = bc.psutil.Process(os.getpid()) if bc.psutil else None
        for ps in (ps_r, ps_i, ps_p):
            bc.proc_snapshot(ps)

        t_start = time.monotonic()
        next_s, deadline = t_start, t_start + args.duration
        while time.monotonic() < deadline:
            now = time.monotonic()
            if now >= next_s:
                samples.append({"relay": bc.proc_snapshot(ps_r), "ingest": bc.proc_snapshot(ps_i), "py": bc.proc_snapshot(ps_p)})
                next_s = now + args.interval
            res = consumer.read_latest()
            if res is None:
                time.sleep(0.005)
            elif len(res[1]) == expected_bytes:
                frames += 1
            else:
                bad += 1
        samples.append({"relay": bc.proc_snapshot(ps_r), "ingest": bc.proc_snapshot(ps_i), "py": bc.proc_snapshot(ps_p)})
        elapsed = max(time.monotonic() - t_start, 0.001)
    finally:
        if consumer is not None:
            consumer.close()
        bc.stop_procs([ffp, ingest, relay])

    f, l = samples[0], samples[-1]
    raw = {
        "valid": frames > 0 and bad == 0,
        "duration_sec": round(elapsed, 2),
        "sample_count": len(samples),
        "frames_read": frames,
        "bad_frames": bad,
        "avg_fps": round(frames / elapsed, 2),
        "relay_cpu_avg": round(sum(s["relay"]["cpu"] for s in samples[1:]) / max(len(samples) - 1, 1), 2),
        "relay_rss_delta_mb": round(l["relay"]["rss_mb"] - f["relay"]["rss_mb"], 2),
        "relay_handles_delta": int(l["relay"]["handles"] - f["relay"]["handles"]),
        "ingest_rss_delta_mb": round(l["ingest"]["rss_mb"] - f["ingest"]["rss_mb"], 2),
        "ingest_handles_delta": int(l["ingest"]["handles"] - f["ingest"]["handles"]),
        "py_rss_delta_mb": round(l["py"]["rss_mb"] - f["py"]["rss_mb"], 2),
    }
    rid = bc.save_run(Path(args.db), f"e2e_soak_{cfg.OS_TAG}", f"hydra_e2e_{cfg.OS_TAG}_{int(args.duration)}s", "hydra_e2e_shm_py", 1, raw["duration_sec"], raw)
    print(f"run_id={rid} status={'PASS' if raw['valid'] else 'FAIL'} frames={frames} fps={raw['avg_fps']} bad={bad} relay_dRSS={raw['relay_rss_delta_mb']}MB relay_dH={raw['relay_handles_delta']} ingest_dH={raw['ingest_handles_delta']}")
    return 0 if raw["valid"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
