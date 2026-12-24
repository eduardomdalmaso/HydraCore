#!/usr/bin/env python3
"""
Stage E — Apples-to-apples Sequential Comparison: HydraCore vs MediaMTX v1.23.0.

Measures server and client resources SEPARATELY, never runs both servers concurrently
against the same camera, verifies 1 upstream RTSP TCP connection via `ss -tnH`,
and strictly redacts all credentials.

NOTE on architectural fairness (explicitly recorded in report):
  - HydraCore `stage_c_fanout`: 1 RTSP/TCP ingest -> N in-process zero-copy `CompressedMediaHub`
    consumers (no loopback RTSP/TCP re-serialization per consumer).
  - MediaMTX v1.23.0 (Podman): 1 RTSP/TCP ingest -> N loopback RTSP/TCP clients (`127.0.0.1:8555`).
  - Client CPU/RAM is reported separately from server CPU/RAM so costs are never conflated.
"""

from __future__ import annotations

import argparse
import json
import os
import subprocess
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path
from typing import Dict, List, Optional


def load_cameras(path: Path) -> List[str]:
    return [
        line.strip()
        for line in path.read_text(encoding="utf-8").splitlines()
        if line.strip() and not line.strip().startswith("#")
    ]


def redact_url(raw: str) -> str:
    u = urllib.parse.urlparse(raw)
    host = u.hostname or ""
    if u.port:
        host = f"{host}:{u.port}"
    path = u.path + (f"?{u.query}" if u.query else "")
    return f"{u.scheme}://***@{host}{path}" if (u.username or u.password) else f"{u.scheme}://{host}{path}"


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


def read_cpu_ticks(pid: int) -> Optional[int]:
    try:
        stat = Path(f"/proc/{pid}/stat").read_text(encoding="utf-8")
        fields = stat[stat.rfind(")") + 2 :].split()
        return int(fields[11]) + int(fields[12])
    except (OSError, ValueError, IndexError):
        return None


def read_fd_count(pid: int) -> Optional[int]:
    try:
        return len(os.listdir(f"/proc/{pid}/fd"))
    except OSError:
        return None


def count_upstream_tcp_conns(port: int) -> int:
    try:
        proc = subprocess.run(
            ["ss", "-tnH", "state", "established", f"dport = :{port}"],
            capture_output=True,
            text=True,
            timeout=2,
        )
        return len([l for l in proc.stdout.splitlines() if l.strip()])
    except Exception:
        return -1


def get_podman_pid(container_name: str) -> Optional[int]:
    try:
        proc = subprocess.run(
            ["podman", "inspect", "--format", "{{.State.Pid}}", container_name],
            capture_output=True,
            text=True,
            timeout=3,
        )
        if proc.returncode == 0 and proc.stdout.strip().isdigit():
            pid = int(proc.stdout.strip())
            return pid if pid > 0 else None
    except Exception:
        pass
    return None


def mtx_api_add_path(api_base: str, name: str, source_url: str) -> None:
    url = f"{api_base}/v3/config/paths/add/{name}"
    body = json.dumps({"source": source_url, "rtspTransport": "tcp"}).encode("utf-8")
    req = urllib.request.Request(url, data=body, headers={"Content-Type": "application/json"}, method="POST")
    try:
        with urllib.request.urlopen(req, timeout=5):
            pass
    except urllib.error.HTTPError as e:
        if e.code == 400:
            # Replace existing path if left over from an interrupted run.
            mtx_api_delete_path(api_base, name)
            with urllib.request.urlopen(req, timeout=5):
                pass
        else:
            detail = e.read().decode("utf-8", errors="replace")[:300]
            raise RuntimeError(f"MediaMTX API {e.code}: {detail}") from e


def mtx_api_delete_path(api_base: str, name: str) -> None:
    url = f"{api_base}/v3/config/paths/delete/{name}"
    req = urllib.request.Request(url, method="DELETE")
    try:
        with urllib.request.urlopen(req, timeout=5):
            pass
    except Exception:
        pass


def mtx_wait_path_ready(api_base: str, name: str, timeout_sec: float = 15.0) -> None:
    url = f"{api_base}/v3/paths/get/{name}"
    deadline = time.monotonic() + timeout_sec
    while time.monotonic() < deadline:
        try:
            with urllib.request.urlopen(url, timeout=3) as resp:
                data = json.loads(resp.read().decode("utf-8"))
                if data.get("ready") is True:
                    return
        except Exception:
            pass
        time.sleep(0.25)
    raise RuntimeError(f"MediaMTX path '{name}' did not become ready within {timeout_sec:.0f}s")


def valid_annexb_count(chunk: bytes) -> int:
    # Fast start-code count for real payload validation on downstream readers.
    return chunk.count(b"\x00\x00\x00\x01")


def run_mediamtx_scenario(
    name: str,
    cam_index: int,
    source_url: str,
    upstream_port: int,
    mtx_rtsp_port: int,
    mtx_api_base: str,
    container_name: str,
    client_binary: str,
    consumers: int,
    slow: bool,
    warmup_sec: float,
    measure_sec: float,
) -> Dict[str, object]:
    mtx_pid = get_podman_pid(container_name)
    if mtx_pid is None:
        return {"scenario": name, "server": "mediamtx", "error": f"container {container_name} not running"}

    path_name = f"bench_cam{cam_index}"
    mtx_api_add_path(mtx_api_base, path_name, source_url)
    mtx_wait_path_ready(mtx_api_base, path_name, timeout_sec=15.0)
    local_rtsp_url = f"rtsp://127.0.0.1:{mtx_rtsp_port}/{path_name}"
    clk_tck = os.sysconf(os.sysconf_names["SC_CLK_TCK"])

    total_clients = consumers + (1 if slow else 0)
    procs: List[subprocess.Popen[bytes]] = []
    client_bytes = [0] * total_clients
    client_startcodes = [0] * total_clients
    stop_flag = threading.Event()
    measure_flag = threading.Event()

    def reader_loop(idx: int, p: subprocess.Popen[bytes], is_slow: bool) -> None:
        assert p.stdout is not None
        while not stop_flag.is_set():
            chunk = p.stdout.read(65536)
            if not chunk:
                break
            if measure_flag.is_set():
                client_bytes[idx] += len(chunk)
                client_startcodes[idx] += valid_annexb_count(chunk)
            if is_slow:
                time.sleep(0.25)

    client_errors: List[str] = []

    def drain_err(p: subprocess.Popen[bytes]) -> None:
        assert p.stderr is not None
        for line in p.stderr:
            txt = line.decode("utf-8", errors="replace").strip()
            if txt and len(client_errors) < 5:
                client_errors.append(txt[:240])

    print(f"[STAGE E] MediaMTX {name} | CAM {cam_index} | consumers={consumers} slow={slow}", flush=True)
    threads: List[threading.Thread] = []
    try:
        for i in range(total_clients):
            is_slow = slow and (i == consumers)
            p = subprocess.Popen(
                [client_binary, "stream", "--url", local_rtsp_url],
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                bufsize=0,
            )
            procs.append(p)
            t_out = threading.Thread(target=reader_loop, args=(i, p, is_slow), daemon=True)
            t_err = threading.Thread(target=drain_err, args=(p,), daemon=True)
            t_out.start()
            t_err.start()
            threads.extend([t_out, t_err])

        time.sleep(warmup_sec)
        measure_flag.set()

        srv_cpu0 = read_cpu_ticks(mtx_pid)
        cli_cpu0 = sum(read_cpu_ticks(p.pid) or 0 for p in procs)
        t0 = time.monotonic()

        srv_mem_samples: List[Dict[str, Optional[int]]] = []
        srv_fds: List[int] = []
        cli_rss_max = 0
        cli_pss_max = 0
        max_upstream = 0

        t_end = t0 + measure_sec
        while time.monotonic() < t_end:
            up = count_upstream_tcp_conns(upstream_port)
            if up > max_upstream:
                max_upstream = up
            srv_mem_samples.append(read_smaps_rollup(mtx_pid))
            sfd = read_fd_count(mtx_pid)
            if sfd is not None:
                srv_fds.append(sfd)
            c_rss = 0
            c_pss = 0
            for p in procs:
                sm = read_smaps_rollup(p.pid)
                c_rss += sm["rss_kb"] or 0
                c_pss += sm["pss_kb"] or 0
            cli_rss_max = max(cli_rss_max, c_rss)
            cli_pss_max = max(cli_pss_max, c_pss)
            time.sleep(2.0)

        t1 = time.monotonic()
        srv_cpu1 = read_cpu_ticks(mtx_pid)
        cli_cpu1 = sum(read_cpu_ticks(p.pid) or 0 for p in procs)
        measure_flag.clear()
        stop_flag.set()
    finally:
        stop_flag.set()
        for p in procs:
            try:
                p.terminate()
                p.wait(timeout=2)
            except Exception:
                try:
                    p.kill()
                except Exception:
                    pass
        mtx_api_delete_path(mtx_api_base, path_name)

    elapsed = max(0.001, t1 - t0)
    srv_cpu_pct = round(((srv_cpu1 - srv_cpu0) / clk_tck) / elapsed * 100.0, 2) if (srv_cpu0 is not None and srv_cpu1 is not None) else None
    cli_cpu_pct = round(((cli_cpu1 - cli_cpu0) / clk_tck) / elapsed * 100.0, 2)
    srv_rss = [m["rss_kb"] for m in srv_mem_samples if m["rss_kb"] is not None]
    srv_pss = [m["pss_kb"] for m in srv_mem_samples if m["pss_kb"] is not None]
    srv_pd = [m["private_dirty_kb"] for m in srv_mem_samples if m["private_dirty_kb"] is not None]

    fast_bytes = client_bytes[:consumers]
    slow_bytes = client_bytes[consumers:]
    res = {
        "scenario": name,
        "server": "mediamtx_v1.23.0_podman",
        "camera_index": cam_index,
        "url_redacted": redact_url(source_url),
        "fast_consumers": consumers,
        "slow_consumer": slow,
        "upstream_tcp_conns_max_via_ss": max_upstream,
        "server_metrics": {
            "cpu_pct_avg": srv_cpu_pct,
            "rss_kb_max": max(srv_rss) if srv_rss else None,
            "pss_kb_max": max(srv_pss) if srv_pss else None,
            "private_dirty_kb_max": max(srv_pd) if srv_pd else None,
            "fd_count_min": min(srv_fds) if srv_fds else None,
            "fd_count_max": max(srv_fds) if srv_fds else None,
        },
        "clients_metrics_separate": {
            "cpu_pct_avg_total": cli_cpu_pct,
            "rss_kb_max_total": cli_rss_max,
            "pss_kb_max_total": cli_pss_max,
            "fast_bytes_min": min(fast_bytes) if fast_bytes else 0,
            "fast_bytes_max": max(fast_bytes) if fast_bytes else 0,
            "fast_bytes_total": sum(fast_bytes),
            "slow_bytes_total": sum(slow_bytes),
            "annexb_startcodes_total": sum(client_startcodes),
            "active_fast_clients_with_data": sum(1 for b in fast_bytes if b > 0),
            "sample_client_errors": client_errors,
        },
    }
    print(
        f"[STAGE E] MediaMTX {name} DONE | upstream_ss={max_upstream} "
        f"srv_cpu={srv_cpu_pct}% srv_rss={res['server_metrics']['rss_kb_max']}KB "
        f"cli_cpu={cli_cpu_pct}% cli_rss={cli_rss_max}KB "
        f"fast_ok={res['clients_metrics_separate']['active_fast_clients_with_data']}/{consumers} "
        f"fd={res['server_metrics']['fd_count_min']}-{res['server_metrics']['fd_count_max']}",
        flush=True,
    )
    return res


def main() -> None:
    parser = argparse.ArgumentParser(description="Stage E MediaMTX Sequential Comparison")
    parser.add_argument("--cameras-file", default="benchmarks/cameras.local.txt")
    parser.add_argument("--cameras", default="1")
    parser.add_argument("--client-binary", default="bin/hydra-engine")
    parser.add_argument("--container", default="mediamtx-bench")
    parser.add_argument("--mtx-rtsp-port", type=int, default=8555)
    parser.add_argument("--mtx-api", default="http://127.0.0.1:9997")
    parser.add_argument("--warmup-sec", type=float, default=5.0)
    parser.add_argument("--measure-sec", type=float, default=30.0)
    parser.add_argument("--output-json", default="benchmarks/stage_e_mediamtx.local.json")
    args = parser.parse_args()

    urls = load_cameras(Path(args.cameras_file))
    cam_indices = [int(x.strip()) for x in args.cameras.split(",") if x.strip()]
    plan = [
        ("E1_1c", 1, False),
        ("E2_5c", 5, False),
        ("E3_10c", 10, False),
        ("E4_25c", 25, False),
        ("E5_10c_slow", 10, True),
    ]

    results = []
    for cam_idx in cam_indices:
        src = urls[cam_idx - 1]
        up_port = urllib.parse.urlparse(src).port or 554
        for s_name, n_cons, slow in plan:
            results.append(
                run_mediamtx_scenario(
                    name=f"{s_name}_CAM{cam_idx}",
                    cam_index=cam_idx,
                    source_url=src,
                    upstream_port=up_port,
                    mtx_rtsp_port=args.mtx_rtsp_port,
                    mtx_api_base=args.mtx_api,
                    container_name=args.container,
                    client_binary=args.client_binary,
                    consumers=n_cons,
                    slow=slow,
                    warmup_sec=args.warmup_sec,
                    measure_sec=args.measure_sec,
                )
            )

    report = {
        "stage": "E_mediamtx_comparison",
        "timestamp_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "methodology": (
            "Sequential comparison using identical camera, RTSP/TCP transport, warm-up and measure window. "
            "Server and client resources are reported separately. Note: HydraCore Stage C uses in-process "
            "zero-copy CompressedMediaHub fan-out, whereas MediaMTX serves N loopback RTSP/TCP sockets."
        ),
        "hydra_stage_c_baseline_ref": "benchmarks/stage_c_results.local.json",
        "results": results,
    }
    out_path = Path(args.output_json)
    out_path.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    os.chmod(out_path, 0o600)
    print(f"[STAGE E] Saved sanitized report to {out_path}", flush=True)


if __name__ == "__main__":
    main()
