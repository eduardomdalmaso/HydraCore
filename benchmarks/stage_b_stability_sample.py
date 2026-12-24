#!/usr/bin/env python3
"""
Stage B — 2-minute Stability Sample per Camera (HydraCore native Rust ingest).

Protocol (per camera, sequential, zero decode):
  - 15s warm-up (discarded from FPS/latency/memory slope)
  - 120s measurement window using CLOCK_MONOTONIC (time.monotonic())
  - Drains stdout & stderr continuously (no pipe deadlock)
  - Samples /proc/<pid>/smaps_rollup (RSS, PSS, Private_Dirty), /proc/<pid>/fd, and child FFmpeg count
  - Strictly redacts all credentials from console output and JSON report

Explicitly distinguishes what IS measured from what hydra-engine `stream` stdout
does NOT expose (e.g., RTP sequence gaps, internal drops, IP packet loss over TCP).
"""

from __future__ import annotations

import argparse
import json
import math
import os
import re
import select
import subprocess
import threading
import time
import urllib.parse
from collections import deque
from pathlib import Path
from typing import Dict, List, Optional, Tuple

CRED_RE = re.compile(r"(rtsps?://)([^/@\s]+)@", re.IGNORECASE)


def redact_url(raw: str) -> str:
    u = urllib.parse.urlparse(raw)
    host = u.hostname or ""
    if u.port:
        host = f"{host}:{u.port}"
    path = u.path + (f"?{u.query}" if u.query else "")
    if u.username or u.password:
        return f"{u.scheme}://***@{host}{path}"
    return f"{u.scheme}://{host}{path}"


def redact_text(text: str) -> str:
    return CRED_RE.sub(r"\1***@", text)


def load_cameras(path: Path) -> List[str]:
    return [
        line.strip()
        for line in path.read_text(encoding="utf-8").splitlines()
        if line.strip() and not line.strip().startswith("#")
    ]


def percentile(values: List[float], p: float) -> Optional[float]:
    if not values:
        return None
    s = sorted(values)
    k = (len(s) - 1) * (p / 100.0)
    f = math.floor(k)
    c = math.ceil(k)
    if f == c:
        return round(s[int(k)], 3)
    return round(s[f] + (s[c] - s[f]) * (k - f), 3)


def linear_slope_per_min(samples: List[Tuple[float, float]]) -> Optional[float]:
    if len(samples) < 2:
        return None
    xs = [t for t, _ in samples]
    ys = [v for _, v in samples]
    n = len(xs)
    mx = sum(xs) / n
    my = sum(ys) / n
    denom = sum((x - mx) ** 2 for x in xs)
    if denom <= 0:
        return None
    slope_per_sec = sum((x - mx) * (y - my) for x, y in zip(xs, ys)) / denom
    return round(slope_per_sec * 60.0, 2)


def read_smaps_rollup(pid: int) -> Dict[str, Optional[int]]:
    out: Dict[str, Optional[int]] = {"rss_kb": None, "pss_kb": None, "private_dirty_kb": None}
    p = Path(f"/proc/{pid}/smaps_rollup")
    try:
        for line in p.read_text(encoding="utf-8").splitlines():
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


def find_ffmpeg_children(parent_pid: int) -> List[Dict[str, object]]:
    found: List[Dict[str, object]] = []
    proc_root = Path("/proc")
    try:
        entries = [e for e in proc_root.iterdir() if e.name.isdigit()]
    except OSError:
        return found
    for entry in entries:
        try:
            stat = (entry / "stat").read_text(encoding="utf-8")
            rparen = stat.rfind(")")
            if rparen == -1:
                continue
            fields = stat[rparen + 2 :].split()
            ppid = int(fields[1])
            if ppid != parent_pid:
                continue
            comm = stat[stat.find("(") + 1 : rparen]
            if "ffmpeg" in comm.lower():
                pid = int(entry.name)
                found.append({"pid": pid, "comm": comm, **read_smaps_rollup(pid)})
        except (OSError, ValueError, IndexError):
            continue
    return found


def detect_nal_keyframe(chunk: bytes, codec: str) -> Tuple[int, int]:
    """Counts Annex-B NAL start codes and keyframes heuristically in a flushed frame chunk."""
    n = len(chunk)
    nal_count = 0
    keyframes = 0
    i = 0
    while i < n - 4:
        if chunk[i] == 0 and chunk[i + 1] == 0:
            if chunk[i + 2] == 1:
                hdr_idx = i + 3
            elif chunk[i + 2] == 0 and chunk[i + 3] == 1:
                hdr_idx = i + 4
            else:
                i += 1
                continue
            if hdr_idx < n:
                nal_count += 1
                b = chunk[hdr_idx]
                if codec == "hevc":
                    nt = (b >> 1) & 0x3F
                    if 16 <= nt <= 21:  # BLA/IDR/CRA
                        keyframes += 1
                else:
                    nt = b & 0x1F
                    if nt == 5:  # H.264 IDR
                        keyframes += 1
            i = hdr_idx + 1
        else:
            i += 1
    return nal_count, keyframes


def sample_ss_tcp_metrics(target_port: Optional[int]) -> Optional[Dict[str, object]]:
    """Lightweight ss -ti snapshot capturing ONLY TCP stats (no payload, no credentials)."""
    if not target_port:
        return None
    try:
        proc = subprocess.run(
            ["ss", "-tinH", f"dport = :{target_port}"],
            capture_output=True,
            text=True,
            timeout=2,
        )
        if proc.returncode != 0 or not proc.stdout.strip():
            return None
        text = proc.stdout
        retrans = re.search(r"retrans:(\d+)/(\d+)", text)
        rtt = re.search(r"rtt:([0-9.]+)/([0-9.]+)", text)
        bytes_rx = re.search(r"bytes_received:(\d+)", text)
        bytes_ack = re.search(r"bytes_acked:(\d+)", text)
        return {
            "retrans_current": int(retrans.group(1)) if retrans else None,
            "retrans_total": int(retrans.group(2)) if retrans else None,
            "rtt_ms": float(rtt.group(1)) if rtt else None,
            "rttvar_ms": float(rtt.group(2)) if rtt else None,
            "bytes_received": int(bytes_rx.group(1)) if bytes_rx else None,
            "bytes_acked": int(bytes_ack.group(1)) if bytes_ack else None,
        }
    except Exception:
        return None


def run_camera_sample(
    cam_index: int,
    url: str,
    codec: str,
    binary: str,
    warmup_sec: float,
    measure_sec: float,
    sample_interval_sec: float,
    read_timeout_sec: float,
) -> Dict[str, object]:
    safe_url = redact_url(url)
    parsed_port = urllib.parse.urlparse(url).port or 554
    t_run_start = time.monotonic()
    t_warmup_end = t_run_start + warmup_sec
    t_run_end = t_warmup_end + measure_sec

    connect_times_ms: List[float] = []
    reconnect_count = 0
    exit_errors: List[str] = []
    stderr_ring: deque[str] = deque(maxlen=25)
    latest_engine_metrics: Optional[Dict[str, object]] = None
    ss_samples: List[Dict[str, object]] = []

    frames_measured = 0
    keyframes_measured = 0
    nals_measured = 0
    bytes_measured = 0
    frames_warmup = 0
    inter_frame_ms: List[float] = []
    fps_buckets: Dict[int, int] = {}
    mem_samples: List[Dict[str, object]] = []
    ffmpeg_seen_total = 0

    proc: Optional[subprocess.Popen[bytes]] = None
    last_frame_t: Optional[float] = None
    last_sample_t = 0.0
    connected_uptime_s = 0.0
    attempt_start_t = 0.0
    got_first_byte = False
    stdout_fd = -1

    def stop_proc() -> None:
        nonlocal proc
        if proc is None:
            return
        try:
            proc.terminate()
            proc.wait(timeout=3)
        except Exception:
            try:
                proc.kill()
                proc.wait(timeout=2)
            except Exception:
                pass
        proc = None

    def drain_stderr(p: subprocess.Popen[bytes]) -> None:
        nonlocal latest_engine_metrics
        assert p.stderr is not None
        for raw_line in iter(p.stderr.readline, b""):
            line = redact_text(raw_line.decode("utf-8", errors="replace").strip())
            if not line:
                continue
            if line.startswith("HYDRA_METRICS:"):
                try:
                    latest_engine_metrics = json.loads(line[len("HYDRA_METRICS:") :])
                except json.JSONDecodeError:
                    pass
                continue
            stderr_ring.append(line)

    def spawn_proc() -> None:
        nonlocal proc, stdout_fd, attempt_start_t, got_first_byte
        attempt_start_t = time.monotonic()
        got_first_byte = False
        child_env = os.environ.copy()
        child_env["HYDRA_METRICS_INTERVAL_MS"] = "5000"
        proc = subprocess.Popen(
            [binary, "stream", "--url", url],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=child_env,
            bufsize=0,
        )
        assert proc.stdout is not None
        stdout_fd = proc.stdout.fileno()
        t = threading.Thread(target=drain_stderr, args=(proc,), daemon=True)
        t.start()

    spawn_proc()

    try:
        while True:
            now = time.monotonic()
            if now >= t_run_end:
                break

            if proc is None:
                reconnect_count += 1
                time.sleep(0.5)
                spawn_proc()
                now = time.monotonic()

            # Periodic resource sampling
            if now - last_sample_t >= sample_interval_sec and proc is not None and proc.poll() is None:
                last_sample_t = now
                sm = read_smaps_rollup(proc.pid)
                fds = read_fd_count(proc.pid)
                ff_children = find_ffmpeg_children(proc.pid)
                ffmpeg_seen_total += len(ff_children)
                ss_info = sample_ss_tcp_metrics(parsed_port)
                if ss_info is not None:
                    ss_samples.append({"t_sec": round(now - t_run_start, 2), "in_measure": now >= t_warmup_end, **ss_info})
                mem_samples.append({
                    "t_sec": round(now - t_run_start, 2),
                    "in_measure": now >= t_warmup_end,
                    "pid": proc.pid,
                    "fd_count": fds,
                    "ffmpeg_children": len(ff_children),
                    **sm,
                })

            remaining = min(read_timeout_sec, max(0.05, t_run_end - now))
            ready, _, _ = select.select([stdout_fd], [], [], remaining)
            now = time.monotonic()

            if not ready:
                if proc is not None and proc.poll() is not None:
                    exit_errors.append(f"exit_code={proc.returncode}")
                    stop_proc()
                    last_frame_t = None
                continue

            chunk = os.read(stdout_fd, 262144)
            if not chunk:
                rc = proc.poll() if proc is not None else None
                exit_errors.append(f"eof_rc={rc}")
                stop_proc()
                last_frame_t = None
                continue

            if not got_first_byte:
                got_first_byte = True
                connect_times_ms.append(round((now - attempt_start_t) * 1000.0, 2))

            if now < t_warmup_end:
                frames_warmup += 1
                last_frame_t = now
                continue

            # Inside 120s measurement window
            if last_frame_t is not None:
                dt = now - last_frame_t
                inter_frame_ms.append(dt * 1000.0)
                if dt < 2.0:
                    connected_uptime_s += dt
            last_frame_t = now

            frames_measured += 1
            bytes_measured += len(chunk)
            nal_c, kf_c = detect_nal_keyframe(chunk, codec)
            nals_measured += nal_c
            keyframes_measured += kf_c

            bucket = int((now - t_warmup_end) // 10) * 10
            if 0 <= bucket < int(measure_sec):
                fps_buckets[bucket] = fps_buckets.get(bucket, 0) + 1
    finally:
        stop_proc()

    measure_mem = [s for s in mem_samples if s["in_measure"]]
    rss_series = [(float(s["t_sec"]), float(s["rss_kb"])) for s in measure_mem if s["rss_kb"] is not None]
    pss_series = [(float(s["t_sec"]), float(s["pss_kb"])) for s in measure_mem if s["pss_kb"] is not None]
    pd_series = [(float(s["t_sec"]), float(s["private_dirty_kb"])) for s in measure_mem if s["private_dirty_kb"] is not None]
    fd_series = [int(s["fd_count"]) for s in measure_mem if s["fd_count"] is not None]

    p50_ms = percentile(inter_frame_ms, 50)
    disc_threshold_ms = max(500.0, (p50_ms or 0.0) * 2.5)
    discontinuities = sum(1 for x in inter_frame_ms if x > disc_threshold_ms)

    avg_fps = round(frames_measured / measure_sec, 2) if measure_sec > 0 else 0.0
    kbps = round((bytes_measured * 8.0 / 1000.0) / measure_sec, 1) if measure_sec > 0 else 0.0

    return {
        "camera_index": cam_index,
        "url_redacted": safe_url,
        "codec_expected": codec,
        "protocol": {
            "warmup_sec": warmup_sec,
            "measure_sec": measure_sec,
            "clock": "CLOCK_MONOTONIC",
            "decode_consumers": 0,
            "transport": "rtsp_tcp_retina_native",
        },
        "connection": {
            "connect_times_ms": connect_times_ms,
            "reconnect_count": reconnect_count,
            "measured_uptime_sec": round(connected_uptime_s, 2),
            "uptime_ratio": round(min(1.0, connected_uptime_s / measure_sec), 4) if measure_sec > 0 else 0.0,
            "exit_errors": exit_errors,
            "stderr_tail_redacted": list(stderr_ring),
        },
        "transport_metrics": {
            "rtp_sequence_gaps": latest_engine_metrics.get("rtp_seq_gaps") if latest_engine_metrics else None,
            "rtp_packets_missing_estimate": latest_engine_metrics.get("rtp_packets_missing_estimate") if latest_engine_metrics else None,
            "incomplete_frames_dropped": latest_engine_metrics.get("incomplete_frames_dropped") if latest_engine_metrics else None,
            "depacketizer_errors": latest_engine_metrics.get("depacketizer_errors") if latest_engine_metrics else None,
            "upstream_stalls_engine": latest_engine_metrics.get("upstream_stalls") if latest_engine_metrics else None,
            "max_upstream_gap_ms_engine": latest_engine_metrics.get("max_upstream_gap_ms") if latest_engine_metrics else None,
            "rtsp_read_timeouts": latest_engine_metrics.get("rtsp_read_timeouts") if latest_engine_metrics else None,
            "tcp_bytes_received_engine": latest_engine_metrics.get("tcp_bytes_received") if latest_engine_metrics else None,
            "ip_packet_loss": None,
            "ip_packet_loss_note": "rtsp_tcp_no_pcap",
            "bytes_received": bytes_measured,
            "bitrate_kbps": kbps,
        },
        "engine_telemetry": latest_engine_metrics,
        "tcp_socket_diagnostics": {
            "samples": [s for s in ss_samples if s["in_measure"]],
        },
        "frames": {
            "frames_warmup_discarded": frames_warmup,
            "read_chunks_received": frames_measured,
            "nals_counted": nals_measured,
            "keyframes_counted": keyframes_measured,
            "internal_dropped_frames": None,
            "internal_dropped_frames_note": "not_exposed_by_hydra_engine_stream_stdout",
            "discontinuities_gt_threshold": discontinuities,
            "discontinuity_threshold_ms": round(disc_threshold_ms, 1),
            "chunks_per_10s_bucket": fps_buckets,
        },
        "performance": {
            "avg_chunks_per_sec": avg_fps,
            "inter_chunk_ms_p50": p50_ms,
            "inter_chunk_ms_p95": percentile(inter_frame_ms, 95),
            "inter_chunk_ms_p99": percentile(inter_frame_ms, 99),
            "inter_chunk_ms_max": round(max(inter_frame_ms), 3) if inter_frame_ms else None,
        },
        "memory_and_processes": {
            "samples_count": len(measure_mem),
            "rss_kb_initial": rss_series[0][1] if rss_series else None,
            "rss_kb_final": rss_series[-1][1] if rss_series else None,
            "rss_kb_max": max(v for _, v in rss_series) if rss_series else None,
            "rss_slope_kb_per_min": linear_slope_per_min(rss_series),
            "pss_kb_initial": pss_series[0][1] if pss_series else None,
            "pss_kb_final": pss_series[-1][1] if pss_series else None,
            "pss_kb_max": max(v for _, v in pss_series) if pss_series else None,
            "pss_slope_kb_per_min": linear_slope_per_min(pss_series),
            "private_dirty_kb_initial": pd_series[0][1] if pd_series else None,
            "private_dirty_kb_final": pd_series[-1][1] if pd_series else None,
            "private_dirty_kb_max": max(v for _, v in pd_series) if pd_series else None,
            "private_dirty_slope_kb_per_min": linear_slope_per_min(pd_series),
            "fd_count_min": min(fd_series) if fd_series else None,
            "fd_count_max": max(fd_series) if fd_series else None,
            "ffmpeg_children_seen": ffmpeg_seen_total,
        },
    }


def main() -> None:
    parser = argparse.ArgumentParser(description="Stage B Stability Sample (HydraCore)")
    parser.add_argument("--cameras-file", default="benchmarks/cameras.local.txt")
    parser.add_argument("--binary", default="bin/hydra-engine")
    parser.add_argument("--cameras", default="1,2,3,4")
    parser.add_argument("--warmup-sec", type=float, default=15.0)
    parser.add_argument("--measure-sec", type=float, default=120.0)
    parser.add_argument("--sample-interval-sec", type=float, default=5.0)
    parser.add_argument("--read-timeout-sec", type=float, default=5.0)
    parser.add_argument("--output-json", default="benchmarks/stage_b_sample.local.json")
    args = parser.parse_args()

    codec_map = {1: "h264", 2: "hevc", 3: "h264", 4: "h264"}
    all_urls = load_cameras(Path(args.cameras_file))
    indices = [int(x.strip()) for x in args.cameras.split(",") if x.strip()]

    results = []
    for idx in indices:
        if idx < 1 or idx > len(all_urls):
            continue
        url = all_urls[idx - 1]
        codec = codec_map.get(idx, "h264")
        print(
            f"[STAGE B] Starting CAM {idx} ({codec}) | warmup={args.warmup_sec:.0f}s measure={args.measure_sec:.0f}s",
            flush=True,
        )
        res = run_camera_sample(
            cam_index=idx,
            url=url,
            codec=codec,
            binary=args.binary,
            warmup_sec=args.warmup_sec,
            measure_sec=args.measure_sec,
            sample_interval_sec=args.sample_interval_sec,
            read_timeout_sec=args.read_timeout_sec,
        )
        results.append(res)
        p = res["performance"]
        c = res["connection"]
        m = res["memory_and_processes"]
        f = res["frames"]
        t = res["transport_metrics"]
        print(
            f"[STAGE B] CAM {idx} DONE | connect={c['connect_times_ms']}ms "
            f"reconnects={c['reconnect_count']} uptime={c['uptime_ratio']*100:.1f}% "
            f"rate={p['avg_chunks_per_sec']} chunks/s bitrate={t['bitrate_kbps']}kbps "
            f"p50/p95/p99={p['inter_chunk_ms_p50']}/{p['inter_chunk_ms_p95']}/{p['inter_chunk_ms_p99']}ms "
            f"disc={f['discontinuities_gt_threshold']} "
            f"rss={m['rss_kb_initial']}->{m['rss_kb_final']}KB (slope={m['rss_slope_kb_per_min']}/m) "
            f"fd={m['fd_count_min']}-{m['fd_count_max']} ffmpeg={m['ffmpeg_children_seen']}",
            flush=True,
        )

    report = {
        "stage": "B_stability_sample",
        "timestamp_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "results": results,
    }
    out_path = Path(args.output_json)
    out_path.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    os.chmod(out_path, 0o600)
    print(f"[STAGE B] Saved sanitized report to {out_path}", flush=True)


if __name__ == "__main__":
    main()
