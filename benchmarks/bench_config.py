"""
Central benchmark configuration for Windows and Linux.
Edit test defaults (ports, durations, fan-out lists, binary overrides) here.
"""

from __future__ import annotations

import os
import platform
from dataclasses import dataclass, field
from pathlib import Path
from typing import List

IS_WINDOWS = os.name == "nt"
OS_TAG = "windows" if IS_WINDOWS else platform.system().lower()
EXE_SUFFIX = ".exe" if IS_WINDOWS else ""

REPO_ROOT = Path(__file__).resolve().parent.parent
BENCH_DIR = Path(__file__).resolve().parent

# Default local (gitignored) files
DB_PATH = BENCH_DIR / "results.local.db"
CAMERAS_FILE = BENCH_DIR / "cameras.local.txt"
STREAMS_FILE = BENCH_DIR / "streams.local.txt"
MEDIAMTX_BENCH_YML = BENCH_DIR / "mediamtx_bench.yml"

# Binary names (resolved automatically via PATH, bin/, target/release/, or WinGet)
HYDRA_BIN_NAME = f"hydra-engine{EXE_SUFFIX}"
MEDIAMTX_BIN_NAME = f"mediamtx{EXE_SUFFIX}"
FFMPEG_BIN_NAME = f"ffmpeg{EXE_SUFFIX}"
MEDIAMTX_RELEASE_URL = "https://github.com/bluenviron/mediamtx/releases"

# SHM directory (Linux tmpfs vs Windows temp dir)
SHM_DIR = Path("/dev/shm") if Path("/dev/shm").exists() else Path(os.environ.get("TEMP", "/tmp"))

# Default ports
MEDIAMTX_RTSP_PORT = 8554
MEDIAMTX_API_PORT = 9997
HYDRA_RELAY_PORT = 8555
HYDRA_MULTI_BASE_PORT = 8560


@dataclass(frozen=True)
class TestDefaults:
    fanout_consumers: List[int] = field(default_factory=lambda: [1, 4, 8])
    synthetic_duration_sec: float = 6.0
    real_compare_duration_sec: float = 8.0
    multistream_duration_sec: float = 15.0
    chaos_hold_sec: float = 2.0
    soak_duration_sec: float = 180.0
    soak_sample_interval_sec: float = 5.0
    warmup_port_timeout_sec: float = 10.0
    warmup_stream_sec: float = 2.0
    e2e_width: int = 1280
    e2e_height: int = 720
    e2e_slots: int = 16


DEFAULTS = TestDefaults()
