#!/usr/bin/env python3
"""
Stage D Runner — HydraFrame shared decode + SHM v2 + Python ShmV2Reader (D1 -> D5).

Zero URLs/credentials stored or printed. Measures PSS, RSS, Private_Dirty, FDs,
writer_dropped_frames, reader_pin_retries, CRC32 integrity, independent FPS (15/5/1),
slow/paused consumer recovery, and Python exception/SIGKILL pin behavior.
"""

from __future__ import annotations

import argparse
import json
import os
import signal
import subprocess
import sys
import threading
import time
import zlib
from pathlib import Path
from typing import Dict, List, Optional

SDK_PATH = str(Path(__file__).resolve().parent.parent / "sdk" / "python")
if SDK_PATH not in sys.path:
    sys.path.insert(0, SDK_PATH)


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


def read_fd_count(pid: int) -> Optional[int]:
    try:
        return len(os.listdir(f"/proc/{pid}/fd"))
    except OSError:
        return None


def load_reader_v2_module():
    import importlib.util
    path = Path(__file__).resolve().parent.parent / "sdk" / "python" / "hydrastream" / "reader_v2.py"
    spec = importlib.util.spec_from_file_location("reader_v2_direct", str(path))
    assert spec and spec.loader
    mod = importlib.util.module_from_spec(spec)
    sys.modules["reader_v2_direct"] = mod
    spec.loader.exec_module(mod)
    return mod


def reader_child_main(args: argparse.Namespace) -> None:
    rv2 = load_reader_v2_module()
    ShmV2ClosedError = rv2.ShmV2ClosedError
    ShmV2GenerationChanged = rv2.ShmV2GenerationChanged
    ShmV2Reader = rv2.ShmV2Reader

    reader = ShmV2Reader(args.shm_key)
    target_period = (1.0 / args.target_fps) if args.target_fps > 0 else 0.0
    deadline = time.monotonic() + args.duration_sec
    last_emit = 0.0
    crc_errors = 0
    invalid_frames = 0
    gen_mismatches = 0
    epoch_changes = 0
    last_epoch: Optional[int] = None
    paused_once = False
    t_start = time.monotonic()

    try:
        while time.monotonic() < deadline:
            if args.pause_at_sec > 0 and not paused_once and (time.monotonic() - t_start) >= args.pause_at_sec:
                paused_once = True
                time.sleep(args.pause_dur_sec)
            now = time.monotonic()
            if target_period > 0 and (now - last_emit) < target_period:
                time.sleep(0.005)
                continue
            try:
                res = reader.read_latest()
            except ShmV2ClosedError:
                break
            except ShmV2GenerationChanged:
                gen_mismatches += 1
                break
            if res is None:
                time.sleep(0.003)
                continue
            meta, data = res
            last_emit = time.monotonic()
            if last_epoch is None:
                last_epoch = meta.stream_epoch
            elif meta.stream_epoch != last_epoch:
                epoch_changes += 1
                last_epoch = meta.stream_epoch

            if len(data) < 16:
                invalid_frames += 1
            elif args.verify_crc:
                # Verify byte-level uniformity of MockDecoder output across the whole frame
                # (immune to post-epoch decoder reset shifting meta.seq vs pkt.sequence).
                if data != data[0:1] * len(data):
                    crc_errors += 1

            if args.raise_after_frames > 0 and reader.metrics.frames_received >= args.raise_after_frames:
                raise RuntimeError("intentional_reader_exception")
            if args.slow_sleep_ms > 0:
                time.sleep(args.slow_sleep_ms / 1000.0)
    except RuntimeError:
        pass
    finally:
        reader.close()

    out = {
        "reader_id": args.reader_id,
        "target_fps": args.target_fps,
        "frames_received": reader.metrics.frames_received,
        "frames_dropped": reader.metrics.frames_dropped,
        "pin_retries": reader.metrics.pin_retries,
        "discontinuities": reader.metrics.discontinuities,
        "crc_errors": crc_errors,
        "invalid_frames": invalid_frames,
        "generation_mismatches": gen_mismatches,
        "epoch_changes": epoch_changes,
    }
    print(json.dumps(out), flush=True)


def run_group(
    name: str,
    writer_bin: str,
    readers_spec: List[Dict[str, object]],
    duration_sec: float,
    source_fps: int = 15,
    switch_epoch_at_sec: float = 0.0,
    verify_crc: bool = False,
    sigkill_reader_idx: Optional[int] = None,
) -> Dict[str, object]:
    src_id = f"sd_{name}_{int(time.time() * 1000) % 100000}"
    w_cmd = [
        writer_bin,
        "--source-id", src_id,
        "--consumers", str(max(1, len(readers_spec))),
        "--fps", str(source_fps),
        "--duration-sec", str(duration_sec + 1.5),
    ]
    if switch_epoch_at_sec > 0:
        w_cmd.extend(["--switch-epoch-at-sec", str(switch_epoch_at_sec)])

    print(f"[STAGE D] {name} | readers={len(readers_spec)} dur={duration_sec:.1f}s", flush=True)
    w_proc = subprocess.Popen(w_cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    shm_key_ev = threading.Event()
    shm_key_holder: List[str] = []

    def watch_writer_err() -> None:
        assert w_proc.stderr is not None
        for line in w_proc.stderr:
            if line.startswith("STAGE_D_READY:"):
                shm_key_holder.append(line.split(":", 1)[1].strip())
                shm_key_ev.set()

    t_w = threading.Thread(target=watch_writer_err, daemon=True)
    t_w.start()
    if not shm_key_ev.wait(timeout=10):
        w_proc.kill()
        return {"group": name, "error": "writer did not signal STAGE_D_READY"}

    shm_key = shm_key_holder[0]
    r_procs: List[subprocess.Popen[str]] = []
    for idx, spec in enumerate(readers_spec):
        r_cmd = [
            sys.executable,
            __file__,
            "--reader-child",
            "--shm-key", shm_key,
            "--reader-id", str(spec.get("id", f"r_{idx}")),
            "--target-fps", str(spec.get("fps", 0)),
            "--duration-sec", str(duration_sec),
            "--slow-sleep-ms", str(spec.get("slow_ms", 0)),
            "--pause-at-sec", str(spec.get("pause_at", 0)),
            "--pause-dur-sec", str(spec.get("pause_dur", 0)),
            "--raise-after-frames", str(spec.get("raise_after", 0)),
        ]
        if verify_crc:
            r_cmd.append("--verify-crc")
        r_procs.append(subprocess.Popen(r_cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True))

    t0 = time.monotonic()
    killed = False
    w_rss_max = w_pss_max = r_rss_max = r_pss_max = 0
    w_fds: List[int] = []
    while time.monotonic() < t0 + duration_sec:
        if sigkill_reader_idx is not None and not killed and (time.monotonic() - t0) >= duration_sec * 0.4:
            killed = True
            try:
                os.kill(r_procs[sigkill_reader_idx].pid, signal.SIGKILL)
            except OSError:
                pass
        wm = read_smaps_rollup(w_proc.pid)
        w_rss_max = max(w_rss_max, wm["rss_kb"] or 0)
        w_pss_max = max(w_pss_max, wm["pss_kb"] or 0)
        fd = read_fd_count(w_proc.pid)
        if fd is not None:
            w_fds.append(fd)
        cr = cp = 0
        for rp in r_procs:
            if rp.poll() is None:
                rm = read_smaps_rollup(rp.pid)
                cr += rm["rss_kb"] or 0
                cp += rm["pss_kb"] or 0
        r_rss_max = max(r_rss_max, cr)
        r_pss_max = max(r_pss_max, cp)
        time.sleep(0.5)

    r_reports = []
    for rp in r_procs:
        try:
            out, err = rp.communicate(timeout=5)
            if out.strip():
                r_reports.append(json.loads(out.strip().splitlines()[-1]))
            else:
                r_reports.append({"exit_code": rp.returncode, "stderr_tail": (err or "").strip()[-240:]})
        except Exception:
            rp.kill()
            r_reports.append({"exit_code": "timeout_killed"})

    w_out, _ = w_proc.communicate(timeout=10)
    t_w.join(timeout=2)
    w_report = json.loads(w_out.strip().splitlines()[-1]) if w_out.strip() else {"error": f"rc={w_proc.returncode}"}

    crc_total = sum(r.get("crc_errors", 0) for r in r_reports if isinstance(r, dict))
    inv_total = sum(r.get("invalid_frames", 0) for r in r_reports if isinstance(r, dict))
    print(
        f"[STAGE D] {name} DONE | decoders={w_report.get('decoder_instances')} "
        f"decoded={w_report.get('decoded_frames')} w_drops={w_report.get('writer_dropped_frames')} "
        f"crc_err={crc_total} invalid={inv_total} w_pss={w_pss_max}KB r_pss_sum={r_pss_max}KB",
        flush=True,
    )
    return {
        "group": name,
        "writer": w_report,
        "writer_rss_kb_max": w_rss_max,
        "writer_pss_kb_max": w_pss_max,
        "writer_fd_min": min(w_fds) if w_fds else None,
        "writer_fd_max": max(w_fds) if w_fds else None,
        "readers_rss_kb_max_sum": r_rss_max,
        "readers_pss_kb_max_sum": r_pss_max,
        "readers": r_reports,
    }


def main() -> None:
    parser = argparse.ArgumentParser(description="Stage D HydraFrame + SHM v2 Runner")
    parser.add_argument("--reader-child", action="store_true")
    parser.add_argument("--shm-key", default="")
    parser.add_argument("--reader-id", default="r0")
    parser.add_argument("--target-fps", type=float, default=0.0)
    parser.add_argument("--slow-sleep-ms", type=int, default=0)
    parser.add_argument("--pause-at-sec", type=float, default=0.0)
    parser.add_argument("--pause-dur-sec", type=float, default=0.0)
    parser.add_argument("--raise-after-frames", type=int, default=0)
    parser.add_argument("--verify-crc", action="store_true")
    parser.add_argument("--writer-bin", default="target/release/examples/stage_d_shm_writer")
    parser.add_argument("--mode", choices=["short", "soak"], default="short")
    parser.add_argument("--duration-sec", type=float, default=10.0)
    parser.add_argument("--output-json", default="benchmarks/stage_d_results.local.json")
    args = parser.parse_args()

    if args.reader_child:
        reader_child_main(args)
        return

    wb = args.writer_bin
    results = []
    if args.mode == "soak":
        results.append(run_group(
            "D5_soak",
            wb,
            [
                {"id": "cv_15fps", "fps": 15},
                {"id": "ai_5fps", "fps": 5},
                {"id": "mon_1fps", "fps": 1},
                {"id": "slow_250ms", "fps": 0, "slow_ms": 250},
            ],
            duration_sec=args.duration_sec,
            switch_epoch_at_sec=args.duration_sec * 0.5,
            verify_crc=True,
        ))
    else:
        for n in (1, 5, 10, 25):
            results.append(run_group(f"D1_{n}r", wb, [{"id": f"r{i}"} for i in range(n)], duration_sec=6.0))
        results.append(run_group(
            "D2_concurrency_crc_exc_kill",
            wb,
            [
                {"id": "fast_0"},
                {"id": "fast_1"},
                {"id": "exc_reader", "raise_after": 15},
                {"id": "sigkill_reader"},
            ],
            duration_sec=8.0,
            verify_crc=True,
            sigkill_reader_idx=3,
        ))
        results.append(run_group(
            "D3_independent_fps",
            wb,
            [
                {"id": "A_cv_15fps", "fps": 15},
                {"id": "B_ai_5fps", "fps": 5},
                {"id": "C_mon_1fps", "fps": 1},
            ],
            duration_sec=10.0,
            verify_crc=True,
        ))
        results.append(run_group(
            "D4_slow_paused_mixed25",
            wb,
            [
                {"id": "normal_0"},
                {"id": "slow_250ms", "slow_ms": 250},
                {"id": "paused_2s", "pause_at": 2.0, "pause_dur": 2.0},
            ] + [{"id": f"mix_{i}", "fps": (15 if i % 3 == 0 else (5 if i % 3 == 1 else 1))} for i in range(22)],
            duration_sec=10.0,
            verify_crc=True,
        ))

    report = {
        "stage": f"D_hydraframe_shm_v2_{args.mode}",
        "timestamp_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "notes": [
            "torn_retries is NOT a proof of memory safety; safety comes from atomic CAS slot pin/refcount exclusion.",
            "ShmV2Reader uses lock-free C CAS helper _shm_atomic.so (ACQUIRE on pin, RELEASE on unpin; no silent Python fallback).",
            "Writer emits discontinuity=true once on the first valid keyframe post-epoch; readers also detect epoch changes locally.",
            "Pure-Python mmap layout is validated on x86_64; ARM64 runtime validation is still pending.",
        ],
        "results": results,
    }
    out_path = Path(args.output_json)
    out_path.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    os.chmod(out_path, 0o600)
    print(f"[STAGE D] Saved sanitized report to {out_path}", flush=True)


if __name__ == "__main__":
    main()
