#!/usr/bin/env python3
"""
Unified SQLite Benchmark CLI for HydraCore (`benchmarks/results.local.db`, chmod 0600).

Commands:
  import  -- Import existing benchmarks/*.local.json into SQLite (use --delete after verifying).
  list    -- List stored runs (filterable by --stage).
  show    -- Show full summary JSON for a run id.
  compare -- Side-by-side comparison of two run ids.
  decode  -- Run Phase 2 real FfmpegDecoder matrix (Software vs CUVID/NVDEC) directly into SQLite.
"""

from __future__ import annotations

import argparse
import json
import os
import sqlite3
import subprocess
import sys
import threading
import time
import urllib.parse
from pathlib import Path
from typing import Dict, List, Optional

DB_DEFAULT = Path("benchmarks/results.local.db")
CAMERAS_DEFAULT = Path("benchmarks/cameras.local.txt")
REAL_DECODE_BIN = (
    "target/release/examples/stage_d_real_decode.exe"
    if os.name == "nt"
    else "target/release/examples/stage_d_real_decode"
)

SCHEMA = """
CREATE TABLE IF NOT EXISTS runs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    ts_utc TEXT NOT NULL,
    git_commit TEXT,
    stage TEXT NOT NULL,
    label TEXT NOT NULL,
    source_file TEXT,
    camera_index INTEGER,
    codec TEXT,
    backend TEXT,
    consumers INTEGER,
    duration_sec REAL,
    raw_json TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS metrics (
    run_id INTEGER NOT NULL,
    key TEXT NOT NULL,
    val_num REAL,
    val_text TEXT,
    FOREIGN KEY(run_id) REFERENCES runs(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_runs_stage ON runs(stage);
CREATE INDEX IF NOT EXISTS idx_metrics_run_key ON metrics(run_id, key);
"""


def get_git_commit() -> str:
    try:
        p = subprocess.run(["git", "rev-parse", "--short", "HEAD"], capture_output=True, text=True, timeout=3)
        return p.stdout.strip() if p.returncode == 0 else "unknown"
    except Exception:
        return "unknown"


def open_db(db_path: Path) -> sqlite3.Connection:
    conn = sqlite3.connect(str(db_path))
    conn.execute("PRAGMA foreign_keys = ON;")
    conn.executescript(SCHEMA)
    if db_path.exists() and os.name != "nt":
        os.chmod(db_path, 0o600)
    return conn


def flatten_metrics(obj: dict, prefix: str = "") -> List[tuple]:
    out = []
    for k, v in obj.items():
        key = f"{prefix}.{k}" if prefix else k
        if isinstance(v, dict):
            out.extend(flatten_metrics(v, key))
        elif isinstance(v, bool):
            out.append((key, 1.0 if v else 0.0, str(v)))
        elif isinstance(v, (int, float)):
            out.append((key, float(v), None))
        elif isinstance(v, str) and len(v) <= 120:
            out.append((key, None, v))
    return out


def insert_run(
    conn: sqlite3.Connection,
    ts_utc: str,
    stage: str,
    label: str,
    raw_obj: dict,
    source_file: str = "",
    camera_index: Optional[int] = None,
    codec: Optional[str] = None,
    backend: Optional[str] = None,
    consumers: Optional[int] = None,
    duration_sec: Optional[float] = None,
    git_commit: Optional[str] = None,
) -> int:
    cur = conn.execute(
        """INSERT INTO runs (ts_utc, git_commit, stage, label, source_file, camera_index, codec, backend, consumers, duration_sec, raw_json)
           VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)""",
        (
            ts_utc,
            git_commit or get_git_commit(),
            stage,
            label,
            source_file,
            camera_index,
            codec,
            backend,
            consumers,
            duration_sec,
            json.dumps(raw_obj),
        ),
    )
    run_id = int(cur.lastrowid)
    rows = [(run_id, k, vn, vt) for k, vn, vt in flatten_metrics(raw_obj)]
    conn.executemany("INSERT INTO metrics (run_id, key, val_num, val_text) VALUES (?, ?, ?, ?)", rows)
    return run_id


def cmd_import(args: argparse.Namespace) -> None:
    conn = open_db(Path(args.db))
    commit = get_git_commit()
    files = sorted(Path("benchmarks").glob("*.local.json"))
    imported = 0
    for f in files:
        already = conn.execute("SELECT COUNT(*) FROM runs WHERE source_file = ?", (f.name,)).fetchone()[0]
        if already > 0 and not args.force:
            print(f"[SKIP] {f.name} already imported ({already} runs)")
            continue
        data = json.loads(f.read_text(encoding="utf-8"))
        ts = data.get("timestamp_utc") or time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
        stage = data.get("stage") or data.get("phase") or f.stem
        items = data.get("results") or data.get("rounds") or [data]
        for idx, item in enumerate(items):
            label = item.get("scenario") or item.get("group") or item.get("label") or f"cam{item.get('camera_index', idx)}"
            cam_idx = item.get("camera_index") or data.get("camera_index")
            codec = item.get("codec_expected") or (item.get("engine_report") or {}).get("codec")
            cons = item.get("fast_consumers") or (item.get("engine_report") or {}).get("fast_consumers")
            dur = (item.get("protocol") or {}).get("measure_sec") or (item.get("report") or {}).get("measure_sec")
            insert_run(
                conn,
                ts_utc=ts,
                stage=stage,
                label=label,
                raw_obj=item,
                source_file=f.name,
                camera_index=cam_idx,
                codec=codec,
                consumers=cons,
                duration_sec=dur,
                git_commit=commit,
            )
            imported += 1
        print(f"[IMPORTED] {f.name} ({len(items)} runs)")
    conn.commit()
    total = conn.execute("SELECT COUNT(*) FROM runs").fetchone()[0]
    print(f"[DB] Total runs in {args.db}: {total} (newly imported: {imported})")

    if args.delete and files:
        for f in files:
            cnt = conn.execute("SELECT COUNT(*) FROM runs WHERE source_file = ?", (f.name,)).fetchone()[0]
            if cnt > 0:
                f.unlink()
                print(f"[DELETED] {f.name} (verified {cnt} runs in DB)")
            else:
                print(f"[KEEP] {f.name} (0 runs found in DB)")


def cmd_list(args: argparse.Namespace) -> None:
    conn = open_db(Path(args.db))
    q = "SELECT id, ts_utc, git_commit, stage, label, camera_index, codec, backend, consumers FROM runs"
    params: list = []
    if args.stage:
        q += " WHERE stage LIKE ?"
        params.append(f"%{args.stage}%")
    q += " ORDER BY id ASC"
    rows = conn.execute(q, params).fetchall()
    print(f"{'ID':>4}  {'UTC':<20}  {'SHA':<7}  {'STAGE':<28}  {'LABEL':<26}  {'CAM':>3}  {'CODEC':<5}  {'BACK':<8}  {'C':>2}")
    for r in rows:
        print(
            f"{r[0]:>4}  {r[1]:<20}  {(r[2] or ''):<7}  {r[3]:<28}  {r[4]:<26}  "
            f"{str(r[5] or '-'):>3}  {str(r[6] or '-'):<5}  {str(r[7] or '-'):<8}  {str(r[8] or '-'):>2}"
        )


def cmd_show(args: argparse.Namespace) -> None:
    conn = open_db(Path(args.db))
    row = conn.execute("SELECT stage, label, raw_json FROM runs WHERE id = ?", (args.run_id,)).fetchone()
    if not row:
        raise SystemExit(f"Run {args.run_id} not found")
    print(f"=== Run #{args.run_id} | {row[0]} | {row[1]} ===")
    print(json.dumps(json.loads(row[2]), indent=2))


def cmd_compare(args: argparse.Namespace) -> None:
    conn = open_db(Path(args.db))
    a = dict(conn.execute("SELECT key, COALESCE(CAST(val_num AS TEXT), val_text) FROM metrics WHERE run_id = ?", (args.id_a,)).fetchall())
    b = dict(conn.execute("SELECT key, COALESCE(CAST(val_num AS TEXT), val_text) FROM metrics WHERE run_id = ?", (args.id_b,)).fetchall())
    print(f"{'METRIC':<45}  {'RUN #' + str(args.id_a):>18}  {'RUN #' + str(args.id_b):>18}")
    for k in sorted(set(a) | set(b)):
        if a.get(k) != b.get(k):
            print(f"{k:<45}  {str(a.get(k, '-')):>18}  {str(b.get(k, '-')):>18}")


def read_smaps_pss_rss(pid: int) -> Dict[str, int]:
    out = {"rss_kb": 0, "pss_kb": 0, "private_dirty_kb": 0}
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


def read_cpu_ticks(pid: int) -> int:
    try:
        stat = Path(f"/proc/{pid}/stat").read_text(encoding="utf-8")
        fields = stat[stat.rfind(")") + 2 :].split()
        return int(fields[11]) + int(fields[12])
    except Exception:
        return 0


def gpu_vram_mb() -> Optional[int]:
    try:
        p = subprocess.run(
            ["nvidia-smi", "--query-gpu=memory.used", "--format=csv,noheader,nounits"],
            capture_output=True, text=True, timeout=3,
        )
        return int(p.stdout.strip().splitlines()[0]) if p.returncode == 0 else None
    except Exception:
        return None


def sample_dmon_continuous(stop_ev: threading.Event, samples: List[Dict[str, int]]) -> None:
    try:
        p = subprocess.Popen(
            ["nvidia-smi", "dmon", "-s", "u", "-d", "1"],
            stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True,
        )
    except Exception:
        return
    try:
        assert p.stdout is not None
        for line in p.stdout:
            if stop_ev.is_set():
                break
            s = line.strip()
            if not s or s.startswith("#"):
                continue
            parts = s.split()
            if len(parts) >= 5 and parts[0].isdigit():
                samples.append({
                    "sm": int(parts[1]), "mem": int(parts[2]),
                    "enc": int(parts[3]), "dec": int(parts[4]),
                })
    finally:
        p.terminate()
        try:
            p.wait(timeout=2)
        except Exception:
            p.kill()


def cmd_decode(args: argparse.Namespace) -> None:
    urls = [l.strip() for l in Path(args.cameras_file).read_text().splitlines() if l.strip() and not l.strip().startswith("#")]
    codec_map = {1: ("h264", 2688, 1520), 2: ("hevc", 2560, 1440), 5: ("h264", 1280, 720)}
    cams = [int(x.strip()) for x in args.cameras.split(",") if x.strip()]
    conn = open_db(Path(args.db))
    clk_tck = os.sysconf(os.sysconf_names["SC_CLK_TCK"])

    # GPU idle baseline before starting matrix
    idle_stop = threading.Event()
    idle_dmon: List[Dict[str, int]] = []
    t_idle = threading.Thread(target=sample_dmon_continuous, args=(idle_stop, idle_dmon), daemon=True)
    t_idle.start()
    time.sleep(3.0)
    idle_stop.set()
    t_idle.join(timeout=3)
    idle_vram = gpu_vram_mb()
    idle_dec = round(sum(x["dec"] for x in idle_dmon) / len(idle_dmon), 2) if idle_dmon else None
    print(f"[GPU IDLE] dec={idle_dec}% vram={idle_vram}MB", flush=True)

    for cam_idx in cams:
        url = urls[cam_idx - 1]
        codec, w, h = codec_map.get(cam_idx, ("h264", 1280, 720))
        for backend in ("software", "cuvid"):
            for n_cons in (1, 3):
                label = f"CAM{cam_idx}_{codec}_{backend}_{n_cons}c"
                print(f"[DECODE] {label} | {w}x{h} warmup={args.warmup_sec}s measure={args.measure_sec}s", flush=True)
                env = os.environ.copy()
                env["HYDRA_DECODE_URL"] = url
                cmd = [
                    args.binary,
                    "--codec", codec, "--backend", backend,
                    "--consumers", str(n_cons),
                    "--width", str(w), "--height", str(h),
                    "--warmup-sec", str(args.warmup_sec),
                    "--measure-sec", str(args.measure_sec),
                ]
                proc = subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env, text=True)
                started = threading.Event()
                ff_pid_holder: List[int] = []
                err_tail: List[str] = []

                def watch_err() -> None:
                    assert proc.stderr is not None
                    for line in proc.stderr:
                        t = line.strip()
                        if t.startswith("REAL_DECODE_MEASURE_START:pid="):
                            ff_pid_holder.append(int(t.split("=", 1)[1]))
                            started.set()
                        elif t and not t.startswith("REAL_DECODE_READY:") and len(err_tail) < 8:
                            err_tail.append(t[:200])

                t_err = threading.Thread(target=watch_err, daemon=True)
                t_err.start()
                dmon_stop = threading.Event()
                dmon_samples: List[Dict[str, int]] = []
                t_dmon = threading.Thread(target=sample_dmon_continuous, args=(dmon_stop, dmon_samples), daemon=True)
                t_dmon.start()

                w_cpu0 = ff_cpu0 = 0
                w_cpu_last = 0
                t0 = None
                t_spawn = time.monotonic()
                run_timeout = max(45.0, args.warmup_sec + args.measure_sec + 30.0)
                timed_out = False
                w_pss_max = ff_pss_max = vram_max = 0
                while proc.poll() is None:
                    if (time.monotonic() - t_spawn) > run_timeout:
                        timed_out = True
                        proc.kill()
                        if ff_pid_holder and ff_pid_holder[0] > 0:
                            try:
                                os.kill(ff_pid_holder[0], 9)
                            except OSError:
                                pass
                        try:
                            proc.wait(timeout=3)
                        except Exception:
                            pass
                        break
                    if started.is_set() and t0 is None:
                        t0 = time.monotonic()
                        w_cpu0 = read_cpu_ticks(proc.pid)
                        w_cpu_last = w_cpu0
                        if ff_pid_holder and ff_pid_holder[0] > 0:
                            ff_cpu0 = read_cpu_ticks(ff_pid_holder[0])
                    if started.is_set():
                        cur_ticks = read_cpu_ticks(proc.pid)
                        if cur_ticks >= w_cpu_last:
                            w_cpu_last = cur_ticks
                        w_pss_max = max(w_pss_max, read_smaps_pss_rss(proc.pid)["pss_kb"])
                        if ff_pid_holder and ff_pid_holder[0] > 0:
                            ff_pss_max = max(ff_pss_max, read_smaps_pss_rss(ff_pid_holder[0])["pss_kb"])
                        vm = gpu_vram_mb()
                        if vm is not None:
                            vram_max = max(vram_max, vm)
                    time.sleep(1.0)

                elapsed = (time.monotonic() - t0) if t0 else args.measure_sec
                w_cpu = round((max(0, w_cpu_last - w_cpu0) / clk_tck) / max(0.01, elapsed) * 100.0, 2)
                dmon_stop.set()
                t_dmon.join(timeout=3)
                out = proc.stdout.read() if proc.stdout else ""
                t_err.join(timeout=2)
                if timed_out:
                    print(f"[TIMEOUT] {label} exceeded {run_timeout:.0f}s err={err_tail}", flush=True)
                    continue
                if proc.returncode != 0 or not out.strip():
                    print(f"[FAIL] {label} rc={proc.returncode} err={err_tail}", flush=True)
                    continue
                rep = json.loads(out.strip().splitlines()[-1])
                dec_avg = round(sum(x["dec"] for x in dmon_samples) / len(dmon_samples), 2) if dmon_samples else None
                sm_avg = round(sum(x["sm"] for x in dmon_samples) / len(dmon_samples), 2) if dmon_samples else None

                full = {
                    "label": label,
                    "camera_index": cam_idx,
                    "gpu_idle_dec_pct": idle_dec,
                    "gpu_idle_vram_mb": idle_vram,
                    "gpu_dec_pct_avg": dec_avg,
                    "gpu_sm_pct_avg": sm_avg,
                    "gpu_vram_mb_max": vram_max,
                    "writer_cpu_pct": w_cpu,
                    "writer_pss_kb_max": w_pss_max,
                    "ffmpeg_pss_kb_max": ff_pss_max,
                    "decoder": rep,
                }
                rid = insert_run(
                    conn,
                    ts_utc=time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
                    stage="phase2_real_decode",
                    label=label,
                    raw_obj=full,
                    camera_index=cam_idx,
                    codec=codec,
                    backend=backend,
                    consumers=n_cons,
                    duration_sec=args.measure_sec,
                )
                conn.commit()
                print(
                    f"[SAVED #{rid}] {label} | active={rep.get('active_backend')} fb={rep.get('fallback_reason')} "
                    f"fps={rep.get('decode_fps')} dec_gpu={dec_avg}% vram={vram_max}MB "
                    f"w_pss={w_pss_max}KB ff_pss={ff_pss_max}KB",
                    flush=True,
                )


def cmd_scale(args: argparse.Namespace) -> None:
    import tempfile

    codec = "hevc" if args.codec.lower() in ("hevc", "h265") else "h264"
    streams_list = [int(x.strip()) for x in args.streams.split(",") if x.strip()]
    backends = [x.strip() for x in args.backends.split(",") if x.strip()]
    conn = open_db(Path(args.db))
    clk_tck = os.sysconf(os.sysconf_names["SC_CLK_TCK"])

    tmp_file: Optional[Path] = None
    input_path = args.input
    if not input_path:
        enc = "libx265" if codec == "hevc" else "libx264"
        fmt = "hevc" if codec == "hevc" else "h264"
        fd, name = tempfile.mkstemp(prefix="hydra_scale_", suffix=f".{fmt}")
        os.close(fd)
        tmp_file = Path(name)
        input_path = str(tmp_file)
        print(f"[GEN] Generating local {args.width}x{args.height}@{args.fps} {codec} Annex-B sample (4s)...", flush=True)
        gen_cmd = [
            "ffmpeg", "-y", "-hide_banner", "-loglevel", "error",
            "-f", "lavfi", "-i", f"testsrc2=size={args.width}x{args.height}:rate={args.fps}",
            "-t", "4", "-c:v", enc, "-pix_fmt", "yuv420p",
            "-g", str(max(1, int(args.fps * 2))), "-bf", "0",
            "-f", fmt, input_path,
        ]
        subprocess.run(gen_cmd, check=True, timeout=60)

    try:
        # GPU idle baseline
        idle_stop = threading.Event()
        idle_dmon: List[Dict[str, int]] = []
        t_idle = threading.Thread(target=sample_dmon_continuous, args=(idle_stop, idle_dmon), daemon=True)
        t_idle.start()
        time.sleep(3.0)
        idle_stop.set()
        t_idle.join(timeout=3)
        idle_vram = gpu_vram_mb()
        idle_dec = round(sum(x["dec"] for x in idle_dmon) / len(idle_dmon), 2) if idle_dmon else None
        print(f"[GPU IDLE] dec={idle_dec}% vram={idle_vram}MB", flush=True)

        for backend in backends:
            for n_streams in streams_list:
                label = f"SCALE_{codec}_{args.width}x{args.height}_{backend}_{n_streams}s"
                print(f"[SCALE] {label} | fps={args.fps} warmup={args.warmup_sec}s measure={args.measure_sec}s", flush=True)
                cmd = [
                    args.binary,
                    "--input", input_path,
                    "--codec", codec,
                    "--backend", backend,
                    "--streams", str(n_streams),
                    "--width", str(args.width),
                    "--height", str(args.height),
                    "--fps", str(args.fps),
                    "--warmup-sec", str(args.warmup_sec),
                    "--measure-sec", str(args.measure_sec),
                ]
                proc = subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
                started = threading.Event()
                ff_pids: List[int] = []
                err_tail: List[str] = []

                def watch_err() -> None:
                    assert proc.stderr is not None
                    for line in proc.stderr:
                        t = line.strip()
                        if t.startswith("SCALE_MEASURE_START:pids="):
                            raw_pids = t.split("=", 1)[1]
                            ff_pids.extend(int(p) for p in raw_pids.split(",") if p.strip().isdigit())
                            started.set()
                        elif t and len(err_tail) < 8:
                            err_tail.append(t[:200])

                t_err = threading.Thread(target=watch_err, daemon=True)
                t_err.start()
                dmon_stop = threading.Event()
                dmon_samples: List[Dict[str, int]] = []
                t_dmon = threading.Thread(target=sample_dmon_continuous, args=(dmon_stop, dmon_samples), daemon=True)
                t_dmon.start()

                w_cpu0 = w_cpu_last = 0
                t0 = None
                t_spawn = time.monotonic()
                run_timeout = max(60.0, args.warmup_sec + args.measure_sec + 45.0)
                timed_out = False
                w_pss_max = ff_pss_total_max = vram_max = 0
                while proc.poll() is None:
                    if (time.monotonic() - t_spawn) > run_timeout:
                        timed_out = True
                        proc.kill()
                        for pid in ff_pids:
                            try:
                                os.kill(pid, 9)
                            except OSError:
                                pass
                        break
                    if started.is_set() and t0 is None:
                        t0 = time.monotonic()
                        w_cpu0 = read_cpu_ticks(proc.pid)
                        w_cpu_last = w_cpu0
                    if started.is_set():
                        cur = read_cpu_ticks(proc.pid)
                        if cur >= w_cpu_last:
                            w_cpu_last = cur
                        w_pss_max = max(w_pss_max, read_smaps_pss_rss(proc.pid)["pss_kb"])
                        ff_sum = sum(read_smaps_pss_rss(pid)["pss_kb"] for pid in ff_pids)
                        ff_pss_total_max = max(ff_pss_total_max, ff_sum)
                        vm = gpu_vram_mb()
                        if vm is not None:
                            vram_max = max(vram_max, vm)
                    time.sleep(1.0)

                elapsed = (time.monotonic() - t0) if t0 else args.measure_sec
                w_cpu = round((max(0, w_cpu_last - w_cpu0) / clk_tck) / max(0.01, elapsed) * 100.0, 2)
                dmon_stop.set()
                t_dmon.join(timeout=3)
                out = proc.stdout.read() if proc.stdout else ""
                t_err.join(timeout=2)
                if timed_out:
                    print(f"[TIMEOUT] {label} exceeded {run_timeout:.0f}s err={err_tail}", flush=True)
                    continue
                if proc.returncode != 0 or not out.strip():
                    print(f"[FAIL] {label} rc={proc.returncode} err={err_tail}", flush=True)
                    continue
                rep = json.loads(out.strip().splitlines()[-1])
                dec_avg = round(sum(x["dec"] for x in dmon_samples) / len(dmon_samples), 2) if dmon_samples else None
                sm_avg = round(sum(x["sm"] for x in dmon_samples) / len(dmon_samples), 2) if dmon_samples else None

                full = {
                    "label": label,
                    "gpu_idle_dec_pct": idle_dec,
                    "gpu_idle_vram_mb": idle_vram,
                    "gpu_dec_pct_avg": dec_avg,
                    "gpu_sm_pct_avg": sm_avg,
                    "gpu_vram_mb_max": vram_max,
                    "writer_cpu_pct": w_cpu,
                    "writer_pss_kb_max": w_pss_max,
                    "ffmpeg_pss_total_kb_max": ff_pss_total_max,
                    "scale": rep,
                }
                rid = insert_run(
                    conn,
                    ts_utc=time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
                    stage="phase3_scale_decode",
                    label=label,
                    raw_obj=full,
                    camera_index=None,
                    codec=codec,
                    backend=backend,
                    consumers=n_streams,
                    duration_sec=args.measure_sec,
                )
                conn.commit()
                print(
                    f"[SAVED #{rid}] {label} | agg_fps={rep.get('aggregate_decode_fps')} "
                    f"dec_gpu={dec_avg}% vram={vram_max}MB ff_pss_total={ff_pss_total_max}KB "
                    f"push_p50={rep.get('push_packet_us_p50')}us e2e_p50={rep.get('decode_e2e_us_p50')}us "
                    f"err={rep.get('errors')}",
                    flush=True,
                )
    finally:
        if tmp_file is not None and tmp_file.exists():
            tmp_file.unlink()


def main() -> None:
    parser = argparse.ArgumentParser(description="HydraCore Unified SQLite Benchmark CLI")
    parser.add_argument("--db", default=str(DB_DEFAULT))
    sub = parser.add_subparsers(dest="cmd", required=True)

    p_imp = sub.add_parser("import")
    p_imp.add_argument("--delete", action="store_true")
    p_imp.add_argument("--force", action="store_true")
    p_imp.set_defaults(func=cmd_import)

    p_ls = sub.add_parser("list")
    p_ls.add_argument("--stage", default="")
    p_ls.set_defaults(func=cmd_list)

    p_sh = sub.add_parser("show")
    p_sh.add_argument("run_id", type=int)
    p_sh.set_defaults(func=cmd_show)

    p_cmp = sub.add_parser("compare")
    p_cmp.add_argument("id_a", type=int)
    p_cmp.add_argument("id_b", type=int)
    p_cmp.set_defaults(func=cmd_compare)

    p_dec = sub.add_parser("decode")
    p_dec.add_argument("--cameras-file", default=str(CAMERAS_DEFAULT))
    p_dec.add_argument("--cameras", default="1,2,5")
    p_dec.add_argument("--binary", default=REAL_DECODE_BIN)
    p_dec.add_argument("--warmup-sec", type=float, default=5.0)
    p_dec.add_argument("--measure-sec", type=float, default=20.0)
    p_dec.set_defaults(func=cmd_decode)

    p_sc = sub.add_parser("scale")
    p_sc.add_argument("--input", default="")
    p_sc.add_argument("--codec", default="h264")
    p_sc.add_argument("--width", type=int, default=2688)
    p_sc.add_argument("--height", type=int, default=1520)
    p_sc.add_argument("--fps", type=float, default=15.0)
    p_sc.add_argument("--streams", default="1,4,8,12")
    p_sc.add_argument("--backends", default="software,cuvid")
    p_sc.add_argument("--binary", default="target/release/examples/stage_scale_decode")
    p_sc.add_argument("--warmup-sec", type=float, default=3.0)
    p_sc.add_argument("--measure-sec", type=float, default=15.0)
    p_sc.set_defaults(func=cmd_scale)

    args = parser.parse_args()
    args.func(args)


if __name__ == "__main__":
    main()
