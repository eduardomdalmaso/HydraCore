"""
Shared helpers for HydraCore cross-platform benchmarks (Windows & Linux).
Handles binary discovery, RTSP readers, process telemetry, MediaMTX config,
and SQLite persistence without ever printing or storing credentials.
"""

from __future__ import annotations

import datetime as dt
import json
import os
import shutil
import socket
import subprocess
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any, Dict, List, Optional

sys.path.insert(0, str(Path(__file__).resolve().parent))
import bench  # noqa: E402
import bench_config as cfg  # noqa: E402

try:
    import psutil
except ImportError:
    psutil = None  # type: ignore


def find_binary(name: str, explicit: Optional[str] = None) -> Optional[Path]:
    if explicit:
        p = Path(explicit)
        return p if p.exists() else None
    found = shutil.which(name)
    if found:
        return Path(found)
    for c in (
        cfg.REPO_ROOT / "bin" / name,
        cfg.REPO_ROOT / "target" / "release" / name,
        cfg.REPO_ROOT / name,
        cfg.BENCH_DIR / name,
    ):
        if c.exists():
            return c.resolve()
    if cfg.IS_WINDOWS and name.lower().startswith("ffmpeg"):
        local_app = os.environ.get("LOCALAPPDATA", "")
        if local_app:
            matches = list(Path(local_app).glob("Microsoft/WinGet/Packages/**/ffmpeg.exe"))
            if matches:
                return matches[0]
    return None


def load_urls(path: Path) -> List[str]:
    if not path.exists():
        return []
    return [
        line.strip()
        for line in path.read_text(encoding="utf-8").splitlines()
        if line.strip() and not line.strip().startswith("#")
    ]


def wait_for_port(host: str, port: int, timeout_sec: float = cfg.DEFAULTS.warmup_port_timeout_sec) -> bool:
    deadline = time.monotonic() + timeout_sec
    while time.monotonic() < deadline:
        try:
            with socket.create_connection((host, port), timeout=0.3):
                return True
        except OSError:
            time.sleep(0.15)
    return False


def wait_for_shm_magic(stream_id: str, timeout_sec: float = 10.0) -> Optional[Path]:
    target = cfg.SHM_DIR / f"hydra_{stream_id}"
    deadline = time.monotonic() + timeout_sec
    while time.monotonic() < deadline:
        if target.exists() and target.stat().st_size >= 64:
            try:
                with open(target, "rb") as f:
                    if f.read(4) == b"RDYH":  # 0x48594452 little-endian ("HYDR")
                        return target
            except OSError:
                pass
        time.sleep(0.05)
    return None


def fetch_mediamtx_path(api_port: int, stream_path: str) -> Optional[Dict[str, Any]]:
    url = f"http://127.0.0.1:{api_port}/v3/paths/get/{stream_path}"
    try:
        with urllib.request.urlopen(url, timeout=2.0) as resp:
            if resp.status == 200:
                return json.loads(resp.read().decode("utf-8"))
    except (urllib.error.URLError, TimeoutError, json.JSONDecodeError, OSError):
        return None
    return None


def start_rtsp_reader(ffmpeg_bin: Path, rtsp_url: str, stderr_target=subprocess.DEVNULL) -> subprocess.Popen:
    return subprocess.Popen(
        [
            str(ffmpeg_bin),
            "-loglevel", "warning",
            "-rtsp_transport", "tcp",
            "-i", rtsp_url,
            "-map", "0:v:0",
            "-f", "null",
            "-",
        ],
        stdout=subprocess.DEVNULL,
        stderr=stderr_target,
    )


def stop_procs(procs: List[Optional[subprocess.Popen]], kill_immediately: bool = False) -> None:
    for p in procs:
        if p is not None and p.poll() is None:
            p.kill() if kill_immediately else p.terminate()
    for p in procs:
        if p is not None:
            try:
                p.wait(timeout=3)
            except subprocess.TimeoutExpired:
                p.kill()


def write_mediamtx_config(
    out_path: Path,
    rtsp_port: int,
    paths: Dict[str, str],
    enable_api: bool = False,
) -> Path:
    lines = [
        f"api: {'yes' if enable_api else 'no'}",
        "rtsp: yes",
        f"rtspAddress: :{rtsp_port}",
        "rtspTransports: [tcp]",
        "paths:",
    ]
    for name, src in paths.items():
        lines.append(f"  {name}:")
        lines.append(f'    source: "{src}"')
        lines.append("    sourceProtocol: tcp")
    out_path.write_text("\n".join(lines) + "\n", encoding="utf-8")
    return out_path


def proc_snapshot(proc: Optional["psutil.Process"]) -> Dict[str, float]:
    if proc is None or psutil is None:
        return {"cpu": 0.0, "rss_mb": 0.0, "handles": 0.0}
    try:
        handles = proc.num_handles() if hasattr(proc, "num_handles") else proc.num_fds()
        return {
            "cpu": proc.cpu_percent(interval=None),
            "rss_mb": proc.memory_info().rss / (1024 * 1024),
            "handles": float(handles),
        }
    except psutil.Error:
        return {"cpu": 0.0, "rss_mb": 0.0, "handles": 0.0}


def sample_group_stats(pids: List[int], duration_sec: float) -> Dict[str, float]:
    if psutil is None:
        time.sleep(duration_sec)
        return {"cpu_pct_avg": -1.0, "rss_mb_avg": -1.0, "rss_mb_max": -1.0}
    procs = []
    for pid in pids:
        try:
            p = psutil.Process(pid)
            p.cpu_percent(interval=None)
            procs.append(p)
        except psutil.Error:
            pass
    cpu_samples: List[float] = []
    rss_samples: List[float] = []
    deadline = time.monotonic() + duration_sec
    while time.monotonic() < deadline:
        time.sleep(0.5)
        c_sum, r_sum = 0.0, 0.0
        for p in procs:
            try:
                c_sum += p.cpu_percent(interval=None)
                r_sum += p.memory_info().rss / (1024 * 1024)
            except psutil.Error:
                pass
        cpu_samples.append(c_sum)
        rss_samples.append(r_sum)
    return {
        "cpu_pct_avg": round(sum(cpu_samples) / len(cpu_samples), 2) if cpu_samples else 0.0,
        "rss_mb_avg": round(sum(rss_samples) / len(rss_samples), 2) if rss_samples else 0.0,
        "rss_mb_max": round(max(rss_samples), 2) if rss_samples else 0.0,
    }


def save_run(
    db_path: Path,
    stage: str,
    label: str,
    backend: str,
    consumers: int,
    duration_sec: float,
    raw_obj: Dict[str, Any],
) -> int:
    payload = {"os": cfg.OS_TAG, "backend": backend, **raw_obj}
    conn = bench.open_db(db_path)
    try:
        rid = bench.insert_run(
            conn,
            ts_utc=dt.datetime.now(dt.timezone.utc).isoformat(),
            stage=stage,
            label=label,
            raw_obj=payload,
            backend=backend,
            consumers=consumers,
            duration_sec=duration_sec,
        )
        conn.commit()
        return rid
    finally:
        conn.close()
