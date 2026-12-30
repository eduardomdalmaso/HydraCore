#!/usr/bin/env python3
"""
Windows HydraCore vs MediaMTX Benchmark Runner.

Saves results into the shared SQLite DB (`benchmarks/results.local.db`) with `os=windows`
so Linux (/dev/shm) and Windows runs never mix.

Captures MediaMTX HTTP API telemetry (`http://127.0.0.1:9997/v3/paths/get/<path>`)
including bytesReceived, bytesSent, active readers, tracks, and verifies reader liveness.
"""

from __future__ import annotations

import argparse
import datetime as dt
import json
import os
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any, Dict, List, Optional

sys.path.insert(0, str(Path(__file__).resolve().parent))
import bench  # noqa: E402

try:
    import psutil
except ImportError:
    psutil = None  # type: ignore

MEDIAMTX_RELEASE_URL = "https://github.com/bluenviron/mediamtx/releases"


def find_binary(name: str, explicit: Optional[str] = None) -> Optional[Path]:
    if explicit:
        p = Path(explicit)
        return p if p.exists() else None
    found = shutil.which(name)
    if found:
        return Path(found)
    for c in (Path("bin") / name, Path(".") / name, Path("benchmarks") / name):
        if c.exists():
            return c.resolve()
    return None


def wait_for_port(host: str, port: int, timeout_sec: float = 10.0) -> bool:
    deadline = time.monotonic() + timeout_sec
    while time.monotonic() < deadline:
        try:
            with socket.create_connection((host, port), timeout=0.3):
                return True
        except OSError:
            time.sleep(0.15)
    return False


def fetch_mediamtx_path_api(api_port: int, stream_path: str) -> Optional[Dict[str, Any]]:
    url = f"http://127.0.0.1:{api_port}/v3/paths/get/{stream_path}"
    try:
        with urllib.request.urlopen(url, timeout=2.0) as resp:
            if resp.status == 200:
                return json.loads(resp.read().decode("utf-8"))
    except (urllib.error.URLError, TimeoutError, json.JSONDecodeError, OSError):
        return None
    return None


def wait_for_mediamtx_ready(api_port: int, stream_path: str, timeout_sec: float = 12.0) -> Optional[Dict[str, Any]]:
    deadline = time.monotonic() + timeout_sec
    while time.monotonic() < deadline:
        data = fetch_mediamtx_path_api(api_port, stream_path)
        if data and data.get("ready"):
            return data
        time.sleep(0.25)
    return None


def read_tail(path: Path, limit: int = 400) -> str:
    try:
        text = path.read_text(encoding="utf-8", errors="replace").strip()
        return text[-limit:] if len(text) > limit else text
    except OSError:
        return ""


def sample_process_stats(pid: int, duration_sec: float) -> Dict[str, float]:
    if psutil is None:
        time.sleep(duration_sec)
        return {"cpu_pct_avg": -1.0, "rss_mb_max": -1.0}
    try:
        proc = psutil.Process(pid)
        proc.cpu_percent(interval=None)
    except psutil.Error:
        return {"cpu_pct_avg": 0.0, "rss_mb_max": 0.0}

    cpu_samples: List[float] = []
    rss_max = 0.0
    deadline = time.monotonic() + duration_sec
    while time.monotonic() < deadline:
        try:
            cpu_samples.append(proc.cpu_percent(interval=0.5))
            rss_mb = proc.memory_info().rss / (1024 * 1024)
            if rss_mb > rss_max:
                rss_max = rss_mb
        except psutil.Error:
            break
    avg_cpu = sum(cpu_samples) / len(cpu_samples) if cpu_samples else 0.0
    return {"cpu_pct_avg": round(avg_cpu, 2), "rss_mb_max": round(rss_max, 2)}


def run_mediamtx_fanout(
    mtx_bin: Path,
    ffmpeg_bin: Path,
    rtsp_port: int,
    api_port: int,
    stream_path: str,
    consumers: int,
    duration_sec: float,
    conn,
) -> int:
    rtsp_url = f"rtsp://127.0.0.1:{rtsp_port}/{stream_path}"
    log_dir = Path(tempfile.mkdtemp(prefix="hydra_mtx_bench_"))
    srv_log = log_dir / "mediamtx.log"
    pub_log = log_dir / "publisher.log"
    rdr_logs = [log_dir / f"reader_{i}.log" for i in range(consumers)]
    files_to_close = []

    def open_log(p: Path):
        f = open(p, "wb")
        files_to_close.append(f)
        return f

    server = subprocess.Popen(
        [str(mtx_bin), "benchmarks/mediamtx_bench.yml"],
        stdout=open_log(srv_log),
        stderr=subprocess.STDOUT,
    )
    publisher = None
    readers: List[subprocess.Popen] = []
    api_start: Optional[Dict[str, Any]] = None
    api_end: Optional[Dict[str, Any]] = None
    stats: Dict[str, float] = {"cpu_pct_avg": 0.0, "rss_mb_max": 0.0}
    alive_readers = 0
    pub_alive = False

    try:
        if not wait_for_port("127.0.0.1", rtsp_port, timeout_sec=8.0):
            raise RuntimeError(f"MediaMTX RTSP port {rtsp_port} did not open: {read_tail(srv_log)}")
        if not wait_for_port("127.0.0.1", api_port, timeout_sec=8.0):
            raise RuntimeError(f"MediaMTX API port {api_port} did not open: {read_tail(srv_log)}")

        # Publish synthetic H.264 stream (baseline profile for universal RTSP compatibility)
        pub_cmd = [
            str(ffmpeg_bin),
            "-loglevel", "warning",
            "-re",
            "-f", "lavfi",
            "-i", "testsrc2=size=1280x720:rate=30",
            "-pix_fmt", "yuv420p",
            "-c:v", "libx264",
            "-profile:v", "baseline",
            "-preset", "ultrafast",
            "-tune", "zerolatency",
            "-g", "30",
            "-f", "rtsp",
            "-rtsp_transport", "tcp",
            rtsp_url,
        ]
        publisher = subprocess.Popen(pub_cmd, stdout=subprocess.DEVNULL, stderr=open_log(pub_log))

        api_start = wait_for_mediamtx_ready(api_port, stream_path, timeout_sec=12.0)
        if not api_start:
            raise RuntimeError(
                f"MediaMTX stream '{stream_path}' never became ready.\n"
                f"publisher stderr: {read_tail(pub_log)}\n"
                f"mediamtx log: {read_tail(srv_log)}"
            )

        for i in range(consumers):
            rcmd = [
                str(ffmpeg_bin),
                "-loglevel", "warning",
                "-rtsp_transport", "tcp",
                "-i", rtsp_url,
                "-map", "0:v:0",
                "-f", "null",
                "-",
            ]
            readers.append(subprocess.Popen(rcmd, stdout=subprocess.DEVNULL, stderr=open_log(rdr_logs[i])))

        # Allow readers to connect before sampling window starts
        time.sleep(1.5)
        api_start = fetch_mediamtx_path_api(api_port, stream_path) or api_start
        stats = sample_process_stats(server.pid, duration_sec)
        api_end = fetch_mediamtx_path_api(api_port, stream_path)
        alive_readers = sum(1 for r in readers if r.poll() is None)
        pub_alive = publisher.poll() is None
    finally:
        for r in readers:
            if r.poll() is None:
                r.terminate()
        if publisher and publisher.poll() is None:
            publisher.terminate()
        if server.poll() is None:
            server.terminate()
        for p in readers + ([publisher] if publisher else []) + [server]:
            try:
                p.wait(timeout=3)
            except subprocess.TimeoutExpired:
                p.kill()
        for f in files_to_close:
            try:
                f.close()
            except OSError:
                pass

    bytes_rx_start = int((api_start or {}).get("bytesReceived", 0))
    bytes_rx_end = int((api_end or {}).get("bytesReceived", 0))
    bytes_tx_start = int((api_start or {}).get("bytesSent", 0))
    bytes_tx_end = int((api_end or {}).get("bytesSent", 0))
    delta_rx_mb = round((bytes_rx_end - bytes_rx_start) / (1024 * 1024), 3)
    delta_tx_mb = round((bytes_tx_end - bytes_tx_start) / (1024 * 1024), 3)
    tx_mbps = round(((bytes_tx_end - bytes_tx_start) * 8) / (duration_sec * 1_000_000), 3) if duration_sec > 0 else 0.0
    api_readers_count = len((api_end or {}).get("readers") or [])

    valid = alive_readers == consumers and pub_alive and api_readers_count >= consumers and bytes_tx_end > bytes_tx_start
    if not valid:
        print(
            f"[WARN] MediaMTX c={consumers} invalid: alive_readers={alive_readers}/{consumers}, "
            f"api_readers={api_readers_count}, pub_alive={pub_alive}, delta_tx_mb={delta_tx_mb}"
        )
        for i, lp in enumerate(rdr_logs):
            tail = read_tail(lp, 200)
            if tail:
                print(f"  reader_{i}: {tail}")
        ptail = read_tail(pub_log, 200)
        if ptail:
            print(f"  publisher: {ptail}")

    raw = {
        "os": "windows" if os.name == "nt" else os.name,
        "backend": "mediamtx",
        "valid": valid,
        "consumers": consumers,
        "alive_readers_end": alive_readers,
        "api_readers_end": api_readers_count,
        "publisher_alive_end": pub_alive,
        "duration_sec": duration_sec,
        "delta_bytes_received_mb": delta_rx_mb,
        "delta_bytes_sent_mb": delta_tx_mb,
        "tx_mbps": tx_mbps,
        "tracks": (api_end or {}).get("tracks", []),
        **stats,
    }
    shutil.rmtree(log_dir, ignore_errors=True)

    ts = dt.datetime.now(dt.timezone.utc).isoformat()
    return bench.insert_run(
        conn,
        ts_utc=ts,
        stage="compare_win",
        label=f"mediamtx_win_c{consumers}_v2",
        raw_obj=raw,
        backend="mediamtx",
        consumers=consumers,
        duration_sec=duration_sec,
    )


def run_hydra_shm_benchmark(hydra_bin: Path, conn) -> int:
    t0 = time.monotonic()
    proc = subprocess.run([str(hydra_bin), "benchmark"], capture_output=True, text=True, timeout=60)
    elapsed = round(time.monotonic() - t0, 3)
    raw = {
        "os": "windows" if os.name == "nt" else os.name,
        "backend": "hydra_shm",
        "exit_code": proc.returncode,
        "elapsed_sec": elapsed,
        "stdout_tail": proc.stdout[-800:],
    }
    ts = dt.datetime.now(dt.timezone.utc).isoformat()
    return bench.insert_run(
        conn,
        ts_utc=ts,
        stage="compare_win_shm",
        label="hydra_shm_win_baseline",
        raw_obj=raw,
        backend="hydra_shm",
        consumers=1,
        duration_sec=elapsed,
    )


def main() -> int:
    parser = argparse.ArgumentParser(description="HydraCore vs MediaMTX Windows SQLite benchmark")
    parser.add_argument("--db", default=str(bench.DB_DEFAULT))
    parser.add_argument("--hydra-bin", default=None)
    parser.add_argument("--mediamtx-bin", default=None)
    parser.add_argument("--ffmpeg-bin", default=None)
    parser.add_argument("--duration", type=float, default=10.0)
    parser.add_argument("--consumers", default="1,4,8")
    parser.add_argument("--rtsp-port", type=int, default=8554)
    parser.add_argument("--api-port", type=int, default=9997)
    parser.add_argument("--stream-path", default="bench_win")
    parser.add_argument("--skip-hydra", action="store_true")
    args = parser.parse_args()

    consumers_list = [int(x.strip()) for x in args.consumers.split(",") if x.strip()]
    hydra_name = "hydra-engine.exe" if os.name == "nt" else "hydra-engine"
    mtx_name = "mediamtx.exe" if os.name == "nt" else "mediamtx"
    ffmpeg_name = "ffmpeg.exe" if os.name == "nt" else "ffmpeg"

    hydra_bin = find_binary(hydra_name, args.hydra_bin)
    mtx_bin = find_binary(mtx_name, args.mediamtx_bin)
    ffmpeg_bin = find_binary(ffmpeg_name, args.ffmpeg_bin)

    conn = bench.open_db(Path(args.db))
    recorded: List[tuple] = []

    if not args.skip_hydra:
        if hydra_bin:
            print(f"[HydraCore] Running SHM baseline: {hydra_bin}")
            rid = run_hydra_shm_benchmark(hydra_bin, conn)
            recorded.append((rid, "hydra_shm", 1))
        else:
            print(f"[WARN] {hydra_name} not found.")

    if not ffmpeg_bin:
        print(f"[WARN] {ffmpeg_name} not found; skipping RTSP fan-out matrix.")
    elif not mtx_bin:
        print(f"[INFO] {mtx_name} not found. Download Windows release at: {MEDIAMTX_RELEASE_URL}")
    else:
        for c in consumers_list:
            print(f"[MediaMTX] Fan-out {c} consumers ({args.duration}s)...")
            rid = run_mediamtx_fanout(
                mtx_bin=mtx_bin,
                ffmpeg_bin=ffmpeg_bin,
                rtsp_port=args.rtsp_port,
                api_port=args.api_port,
                stream_path=args.stream_path,
                consumers=c,
                duration_sec=args.duration,
                conn=conn,
            )
            recorded.append((rid, "mediamtx", c))

    conn.commit()
    conn.close()

    print("\nSaved benchmark runs:")
    for rid, backend, c in recorded:
        print(f"  run_id={rid} backend={backend} consumers={c}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
