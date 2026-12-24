# HydraCore

> **High-performance, split-plane media ingest, 1:N fan-out, and lazy shared decoding engine in Go & Rust — with zero-copy SHM v2 for computer vision analytics.**

[**English**] | [**Português do Brasil**](README.pt-BR.md)

[![License](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.23+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Rust](https://img.shields.io/badge/Rust-1.80+-000000?logo=rust&logoColor=white)](https://www.rust-lang.org/)
[![NVIDIA GPU](https://img.shields.io/badge/NVIDIA-NVDEC%20%7C%20NVENC%20%7C%20CUDA-76B900?logo=nvidia&logoColor=white)](https://developer.nvidia.com/)
[![Engine](https://img.shields.io/badge/Data%20Plane-hydra--engine%20%7C%20Tokio-orange)](crates/hydra-engine)

> **Current validation target:** `x86_64` Linux + NVIDIA GeForce RTX 5090 (32 GB VRAM).
> **Legacy name:** Originally built as *HydraStream* — the Go Control Plane and Python package name (`hydrastream`) retain that name for compatibility while the split-plane platform is organized under **HydraCore**.

---

## The Problem

In scaled video management and computer vision pipelines, connecting multiple downstream analytics workers directly to cameras creates three major bottlenecks:

1. **Redundant Video Decoding:** Every analytics worker independently decodes H.264/H.265 streams via OpenCV/FFmpeg, saturating CPU and GPU memory.
2. **Repeated Ingestion Connections:** Multiple consumers open duplicate RTSP streams against cameras or relays, multiplying network load and file descriptors.
3. **Uncontrolled Frame Rates:** Models that only need 1–5 FPS often decode and process 15–30 FPS, wasting 80–90% of compute on redundant frames.

---

## Architecture Overview (Split-Plane)

**HydraCore** separates control from media hot paths:

- **Go Control Plane (`HydraStream` `:8080`):** Lifecycle management, REST API, authentication, Swagger/OpenAPI, telemetry, and typed IPC control over Unix Domain Sockets (`0600` + `SO_PEERCRED`). No media decoding or FFmpeg in Go.
- **Rust Data Plane (`hydra-engine` `:8085` & `:1935`):**
  - **Single-ingest compressed fan-out (`CompressedMediaHub`):** One upstream RTSP/TCP connection feeds N consumers in-process via `Arc<[u8]>` with zero decode overhead and GOP-aware slow-consumer isolation.
  - **Lazy shared decode (`HydraFrame`):** Decoders are created only when at least one decoded consumer attaches, and shared across all consumers with the same `(source_id, pixel_format, resolution)`. Automatic teardown after idle grace period.
  - **SHM v2 (`Pin/Refcount` + Lock-Free CAS):** 8-slot, 64-byte-aligned POSIX shared memory ring buffer with `OPEN → CLOSING → CLOSED` lifecycle, `generation` and `stream_epoch` tracking, and non-blocking writer drop policy when all slots are pinned.
  - **Native RTSP / RTMP Push & WSP Binary Egress:** Embedded RTMP push (`:1935`) and binary WebSocket Stream Protocol (`:8085`) for W3C WebCodecs playback, plus optional on-demand NVENC transcoding.
- **Python Zero-Copy SDK (`sdk/python/hydrastream/`):** `ShmV2Reader` backed by a mandatory, fail-closed C11 CAS atomic helper (`_shm_atomic.so`, `__atomic_compare_exchange_n` with `ACQUIRE`/`RELEASE`). Legacy v1 `SharedMemoryReader` remains temporarily for compatibility (deprecated).

```mermaid
flowchart TD
    subgraph Ingress [Stream Ingress]
        IPCam[RTSP / IP Cameras]
        RTMP_Pub[OBS / Drones / RTMP Push :1935]
    end

    subgraph GoControl [Go Control Plane :8080]
        RESTRouter[REST API /api/v1 & Telemetry]
        MediaClient[MediaEngineClient]
    end

    subgraph RustData [Rust Data Plane - hydra-engine]
        RtspIngest[RTSP/TCP Ingest + Lock-Free Telemetry]
        Hub[CompressedMediaHub - 1:N Arc Zero-Copy]
        FrameMgr[HydraFrame - Lazy Shared Decoder]
        ShmV2[SHM v2 Ring Buffer - Pin/Refcount + CAS]
        WSPServer[Binary WSP Server :8085]
        RTMPServer[Native RTMP Push :1935]
    end

    subgraph Consumers [Consumers]
        Web[WebCodecs Players / Legacy H.264]
        PyV2[Python ShmV2Reader + _shm_atomic.so]
        CV[OpenCV / YOLO / Triton Workers]
    end

    IPCam -->|RFC 2326 TCP| RtspIngest
    RTMP_Pub -->|RTMP Push| RTMPServer
    MediaClient -->|UDS 0600 + SO_PEERCRED| RustData
    RESTRouter --> MediaClient
    RtspIngest --> Hub
    RTMPServer --> Hub
    Hub -->|Passthrough Compressed| WSPServer
    Hub -->|On-Demand Only| FrameMgr
    FrameMgr --> ShmV2
    WSPServer --> Web
    ShmV2 -->|Independent target_fps| PyV2
    PyV2 --> CV
```

### Key Engineering Guarantees

- **Strict Credential Hygiene:** RTSP URLs and credentials are never passed via CLI arguments (`argv` / `ps aux`), never logged in plaintext, and never committed. Local camera lists and SQLite benchmark databases are kept `chmod 0600` and gitignored.
- **Fail-Closed Atomics (SHM v2):** `reader_v2.py` refuses to fall back silently to pure Python non-atomic reads/writes; if `_shm_atomic.so` is missing, initialization fails loudly.
- **Lock-Free Ingest Telemetry (`rtsp/ingest_metrics.rs`):** Tracks RTP sequence gaps via modular `i16` diff (handling `u16` wraparound and SSRC resets), `rtp_packets_missing_estimate`, `incomplete_frames_dropped`, `depacketizer_errors`, `upstream_stalls`, `max_upstream_gap_ms`, `tcp_bytes_received`, and a bounded ring of the last 16 `StreamEpoch` records.
- **No Unbounded Queues / No `panic!` on Hot Paths:** Bounded per-consumer queues with GOP-aware drop and explicit `Result`/`Option` error handling.

---

## Verified Real-Camera Benchmarks (`benchmarks/results.local.db`)

All recent benchmarks are orchestrated by [`benchmarks/bench.py`](benchmarks/bench.py) and stored in a local SQLite database (`benchmarks/results.local.db`, `chmod 0600`, gitignored). No credentials, IPs, or camera paths are ever written to the database or this README.

### Test Profiles (Generic, Redacted)

| Alias | Codec & Profile | Resolution | Measured FPS | Bitrate | GOP |
| :--- | :--- | :---: | :---: | :---: | :---: |
| **CAM 1** | H.264 Main | `2688×1520` | ~15.3 FPS | ~3.36 Mbps | 30 (~2.0s) |
| **CAM 2** | HEVC Main | `2560×1440` | ~15.2 FPS | ~1.99 Mbps | 15 (~1.0s) |
| **CAM 3** | H.264 High | `352×240` | ~7.2 FPS | ~53 kbps | 14 (~1.9s) |
| **CAM 4** | H.264 Main | `960×1080` | ~30.2 FPS | ~1.07 Mbps | 60 (~2.0s) |
| **CAM 5** | H.264 High (local LAN) | `1280×720` | ~14.7–15.0 FPS | ~571 kbps | 30 (~2.0s) |

### Stage B — 2-Minute Ingest Stability & Telemetry

Single RTSP/TCP connection per camera, 15s warm-up discarded, 120s steady-state measurement (`CLOCK_MONOTONIC`), zero decode, correlated with `ss -tinH`:

| Camera | RTP Gaps | Depkt Errors | Stalls (`max_gap`) | TCP Retrans | Reconnects | RSS Growth | FDs |
| :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| **CAM 1** | 0 | 0 | 0 (`202 ms`) | 0 | 0 | `5.81 → 5.82 MB` | `10` |
| **CAM 2** | 1 (5 pkts est.) | 0 | 8 (`1354 ms`) | 0 | 0 | `5.62 → 5.65 MB` | `10` |
| **CAM 4** | 0 | 0 | 1 (`593 ms`) | 0 | 0 | `6.22 → 6.23 MB` | `10` |

*CAM 3 (initial sample): 0 reconnects, 0 discontinuities, RSS `5.74 → 5.76 MB`, 10 FDs fixed.*

### Stage C — Compressed 1:N Fan-Out & Slow-Consumer Isolation

Single upstream RTSP/TCP connection (externally verified with `ss -tnp`), **zero decode**, valid payload checks, and 0 drops on all fast consumers:

| Scenario | Consumers | Upstream TCP | Decoder Active | CPU | RSS / PSS | Latency `p50 / p95 / p99` | Slow Drops |
| :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| **CAM 1** (`C1`) | 1 | `1` | `false` | 0.36% | `7.20 / 4.64 MB` | `31 / 54 / 215 µs` | — |
| **CAM 1** (`C4`) | 25 | `1` | `false` | **0.39%** | **`7.38 / 4.81 MB`** | **`44 / 70 / 342 µs`** | — |
| **CAM 1** (`C5`) | 10 + 1 slow | `1` | `false` | — | — | 10 fast: `450/450` | `380` (`max_q=7`) |
| **CAM 2 HEVC** (`C5`) | 25 + 1 slow | `1` | `false` | — | — | 25 fast: `450/450` | `381` (`max_q=7`) |

Scaling **CAM 1** from 1 to 25 consumers added only **+0.03% CPU** and **+176 KB RSS** total, keeping `10` fixed file descriptors.

### Stage D — Shared Decode, SHM v2 CAS Fix & 15-Minute Soak (`D1–D5 v2`)

Comparing pure-Python non-atomic `_pin_slot`/`_unpin_slot` vs the C11 CAS atomic helper (`_shm_atomic.so`, commit `e02c7fe`):

| Test | Configuration | `writer_dropped_frames` | `crc_errors` / `invalid` | Decoders | Writer PSS / FDs |
| :--- | :--- | :---: | :---: | :---: | :---: |
| **`D1_25r` (before CAS)** | 25 Python readers (non-atomic) | **`66`** (lost update) | — | 1 | — |
| **`D1_25r` (after CAS)** | 25 Python readers (`_shm_atomic.so`) | **`0`** | **`0 / 0`** | **1** | `1.22 MB / 4` |
| **`D3` (multi-FPS)** | 15 / 5 / 1 FPS (10s) | `0` | `0 / 0` | **1** | `14.2 / 5.0 / 1.0 FPS` |
| **`D5 v2` (15-min soak)** | 4 readers (15/5/1/4 FPS) + epoch switch | **`0`** (`13,506/13,506`) | **`0 / 0`** | **1** | `1.64 MB / 4` |

`D5 v2` verified **1 shared decoder**, **0 pin retries**, **`11 / 18 / 69 µs`** writer publish latency (`p50/p95/p99`), and `epoch_changes=1` detected independently by **4/4** readers (including the slow 1 FPS reader that skipped the first post-epoch keyframe).

### Stage E — Reference Run vs. MediaMTX v1.23.0 (CAM 1, 25 Consumers)

| System | Upstream TCP | Transport Tested | Server CPU | Server PSS | Server FDs |
| :--- | :---: | :--- | :---: | :---: | :---: |
| **HydraCore (`CompressedMediaHub`)** | `1` | In-process zero-copy fan-out | `0.39%` | `4.81 MB` | `10` |
| **MediaMTX v1.23.0 (Podman)** | `1` | Full loopback RTSP/TCP egress | `4.25%` | `55.31 MB` | `45` |

> **Methodological caveat:** Stage E did **not** compare two identical RTSP/TCP servers side by side. HydraCore ran in-process zero-copy distribution, while MediaMTX serialized and transmitted full RTSP/TCP streams to 25 loopback clients (clients measured separately: `2.32% CPU`, `24.32 MB PSS`). Both systems kept `1` upstream connection, `0` client errors, valid Annex-B output, and full slow-consumer isolation.

### Phase 1 — Local CAM 5 Periodicity Diagnostic

Measured over 180s (`2,700/2,700` frames, `15.00 FPS`, `0` RTP loss): comparing `hydracore_direct` vs `mediamtx_relay` confirmed healthy `retina` RTSP/TCP ingest and raw 90 kHz RTP pacing (`p50 79–80 ms`, `p95 81–82 ms`). Four short `259–278 ms` stalls in the direct run clustered in a single 11-second Wi-Fi jitter window (RTT `5.39 → 11.88 ms`, `0` retransmissions).

### Phase 2 — Real Decode Matrix (`Software` vs. `CUVID`/NVDEC, Runs `#53–#64`)

Measured over 20s steady-state after 5s warm-up (`CLOCK_MONOTONIC`) on **RTX 5090** (baseline idle VRAM `~24.1 GB`, `dec% = 0.0%`). All **12/12 runs** completed with **`0` timeouts, `0` crashes, `0` writer drops, `1` shared decoder**, and **`fallback_reason = None`** on every `FfmpegCuvid` run:

| Camera | Backend | Cons | Ingest / Decoded | FPS | `dec%` (NVDEC) | `ff_pss` | VRAM Max | `push_packet_us` `p50 / p95 / p99` |
| :--- | :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| **CAM 1** (H.264 4MP) | `FfmpegSoftware` | 1 / 3 | `300/300` · `300/300` | `15.0` | `0.0%` | `408 / 425 MB` | `24,152 / 24,124 MB` | `579/708/805` · `582/700/861 µs` |
| **CAM 1** (H.264 4MP) | **`FfmpegCuvid`** | 1 / 3 | `300/300` · `300/300` | `15.0` | **`0.54 / 1.04%`** | **`313 / 319 MB`** | `24,708 / 24,685 MB` | **`359/515/632` · `334/505/580 µs`** |
| **CAM 2** (HEVC 2K) | `FfmpegSoftware` | 1 / 3 | `302/300` · `300/300` | `15.0` | `0.0%` | `491 / 474 MB` | `24,131 / 24,135 MB` | `533/1458/2315` · `517/685/1205 µs` |
| **CAM 2** (HEVC 2K) | **`FfmpegCuvid`** | 1 / 3 | `300/300` · `300/300` | `15.0` | **`0.74 / 1.04%`** | **`301 / 302 MB`** | `24,698 / 24,654 MB` | **`305/654/1363` · `318/631/1500 µs`** |
| **CAM 5** (H.264 720p) | `FfmpegSoftware` | 1 / 3 | `301/301` · `300/300` | `15.05 / 15.0` | `0.0%` | `140 / 136 MB` | `24,074 / 24,074 MB` | `66/88/107` · `64/87/114 µs` |
| **CAM 5** (H.264 720p) | **`FfmpegCuvid`** | 1 / 3 | `300/300` · `300/300` | `15.0` | `0.0%` | `182 / 182 MB` | `24,606 / 24,606 MB` | `63/82/106` · `61/81/102 µs` |

> **Key takeaways:**
> - **Metric definition (`push_packet_us`):** Values above measure **submission latency** (`push_packet`: enqueue to `stdin` + drain ready frames + SHM publish), **not** true packet-in → same-frame-out decode latency. Because FFmpeg runs asynchronously with a DPB, true per-frame `decode_e2e_us` is instrumented separately via `TimestampTracker::InputStamp::enqueued_at`.
> - **Why 4MP/2K favor CUVID in host RAM while 720p favors Software:** The DPB (Decoded Picture Buffer) scales with `resolution × reference_frames`. At 720p (`~1.38 MB/frame` NV12), the software DPB is small (`136–140 MB` PSS), so fixed CUDA/CUVID context overhead (`~+532 MB` VRAM, `+42–46 MB` PSS) costs more than it saves. At 4MP (`~6.13 MB/frame`) and 2K HEVC (`~5.53 MB/frame`), keeping the DPB on GPU VRAM cuts FFmpeg host PSS from `408–491 MB` down to **`301–319 MB`** and lowers `push_packet_us` `p50` by **~1.7×**.
> - **720p `dec% = 0.0%` and scaling limit:** On CAM 5 CUVID, `dec% = 0.0%` means the backend executed cleanly (`fallback_reason = None`) with NVDEC utilization below the 1-second `dmon` sampling granularity — not zero hardware usage. At higher camera counts, the bottleneck is expected to hit **GPU→RAM NV12 copy bandwidth / pipe & process overhead** before saturating RTX 5090 NVDEC silicon.
> - **Circular pipe deadlock fixed:** Running `FfmpegCuvid` initially deadlocked when `stdin.write_all` ran synchronously with a blocking `stdout_thread` channel (`bounded(8)`). Moving `stdin` to a dedicated thread (`bounded(32)`), draining `stdout_rx` while `stdin_tx` is full, and dropping both channel endpoints before `join()` in `shutdown()` resolved all 12/12 runs with zero drops.
> - **Harness note:** `writer_cpu_pct` was omitted from this table because `bench.py` sampled `/proc/<pid>/stat` after process exit (producing negative values); fixed in `benchmarks/bench.py` for future runs.

### Phase 3 — Local Multi-Camera Scale (`4MP H.264 2688×1520 @ 15 FPS`, Runs `#65–#72`)

Local Annex-B streams (`1 → 12` concurrent `FfmpegDecoder` instances, 3s warm-up + 15s steady-state, **0 errors, 0 crashes, 0 timeouts**). Every CUVID run stayed strictly on `FfmpegCuvid` (`fallback_reason = None`):

| Backend | Streams | Agg FPS | `dec%` (NVDEC) | VRAM Delta | Host `ff_pss` | `W_CPU` | `push_packet_us` `p50` | True `decode_e2e_us` `p50` |
| :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| `FfmpegSoftware` | 1 | `16.67` | `0.0%` | `-7 MB` | `431.6 MB` | `1.74%` | `8 µs` | `1,400 ms` |
| `FfmpegSoftware` | 4 | `66.53` | `0.0%` | `+31 MB` | `1,650.2 MB` | `15.90%` | `10 µs` | `1,400 ms` |
| `FfmpegSoftware` | 8 | `132.53` | `0.0%` | `+64 MB` | `3,356.8 MB` | `38.11%` | `12 µs` | `1,533 ms` |
| `FfmpegSoftware` | 12 | `199.53` | `0.0%` | `+81 MB` | **`4,800.5 MB`** | **`63.42%`** | `24 µs` | **`1,467 ms`** |
| **`FfmpegCuvid`** | 1 | `17.27` | `0.68%` | `+648 MB` | `324.7 MB` | `1.60%` | `8 µs` | `800 ms` |
| **`FfmpegCuvid`** | 4 | `69.40` | `3.95%` | `+2,324 MB` | `1,228.9 MB` | `15.56%` | `9 µs` | `733 ms` |
| **`FfmpegCuvid`** | 8 | `138.33` | `3.16%` | `+4,594 MB` | `2,479.3 MB` | `47.99%` | `11 µs` | `733 ms` |
| **`FfmpegCuvid`** | 12 | **`207.40`** | **`5.85%`** | **`+6,872 MB`** | **`3,734.9 MB`** | **`78.28%`** | `11 µs` | **`800 ms`** |

> **What this proved:**
> - **First real bottleneck is VRAM per CUDA context + pipe/host overhead, NOT NVDEC silicon:** Each FFmpeg CUVID subprocess consumes **`~566–597 MB` VRAM** (`+6.87 GB` for 12 H.264 streams; `+18.11 GB` for 32 streams) while NVDEC silicon is only **`5.85%` at 12 streams** and **`15.52%` at 32 streams**. That motivated the explicit RAII `CuvidBudget` (`HYDRA_MAX_CUVID_SESSIONS` + `HYDRA_MIN_CUVID_FREE_VRAM_MB`) with transparent fallback to Software under `DecoderBackendPolicy::Auto`.
> - **True `decode_e2e_us` is ~1.8–2.1× faster on CUVID** (`~733–800 ms` vs `~1.40–1.53 s` `p50` on H.264 4MP; `~467–600 ms` vs `~1.13–1.27 s` on HEVC 2K), confirming why `push_packet_us` (`8–24 µs`) must never be conflated with real packet-in → same-frame-out decode latency.
> - **Host RAM savings scale linearly:** At 12 streams, CUVID saves **`~1.07 GB`** of FFmpeg host `PSS` on H.264 4MP (`3,735 MB` vs `4,801 MB`) and **`~1.57 GB`** on HEVC 2K (`3,394 MB` vs `4,961 MB`).

### Phase 3b — HEVC 2K (`2560×1440 @ 15 FPS`, `#73–#80`) & H.264 4MP High-Scale (`16–32`, `#81–#83`)

Measured with Ollama unloaded (`~1.53–1.58 GB` idle VRAM, **`~29.7 GB` free**). **0 errors, 0 crashes, 0 timeouts** across all 11 runs:

| Profile | Backend | Streams | Agg FPS | `dec%` | VRAM Delta | Host `ff_pss` | `W_CPU` | `push p99` | True `e2e p50` |
| :--- | :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| **HEVC 2K** | `FfmpegSoftware` | 1 | `17.27` | `0.0%` | `+92 MB` | `449.1 MB` | `1.73%` | `25 µs` | `1,133 ms` |
| **HEVC 2K** | `FfmpegSoftware` | 12 | `206.67` | `0.0%` | `+55 MB` | **`4,961.0 MB`** | `62.87%` | `3,217 µs` | `1,133 ms` |
| **HEVC 2K** | **`FfmpegCuvid`** | 1 | `17.80` | `0.74%` | `+649 MB` | `345.0 MB` | `1.74%` | `23 µs` | `600 ms` |
| **HEVC 2K** | **`FfmpegCuvid`** | 4 | `71.67` | `5.21%` | `+2,426 MB` | `1,182.7 MB` | `15.87%` | `48 µs` | `467 ms` |
| **HEVC 2K** | **`FfmpegCuvid`** | 8 | `142.47` | `5.53%` | `+4,791 MB` | `2,342.8 MB` | `44.88%` | `89 µs` | `533 ms` |
| **HEVC 2K** | **`FfmpegCuvid`** | 12 | **`214.00`** | `5.70%` | `+7,160 MB` | **`3,394.0 MB`** | `77.06%` | **`406 µs`** | **`533 ms`** |
| **H.264 4MP** | **`FfmpegCuvid`** | 16 | `275.47` | `7.50%` | `+9,059 MB` | `5,072.9 MB` | `109.63%` | `665 µs` | `867 ms` |
| **H.264 4MP** | **`FfmpegCuvid`** | 24 | `390.33` | `11.81%` | `+13,590 MB` | `7,214.6 MB` | `141.47%` | `10,447 µs` | `800 ms` |
| **H.264 4MP** | **`FfmpegCuvid`** | **32** | **`482.87`** | **`15.52%`** | **`+18,108 MB`** | **`9,958.1 MB`** | **`188.49%`** | **`43,731 µs`** | **`1,000 ms`** |

> **High-scale takeaway & caveats (specific to this RTX 5090 + driver + FFmpeg subprocess setup):**
> - On RTX 5090, **32 simultaneous 4MP H.264 streams hit `482.87 FPS` aggregate** with `15.52%` reported NVDEC (`dec%`), while **VRAM (`+18.11 GB` across 32 contexts)**, **FFmpeg host RAM (`9.96 GB` PSS)**, and **pipe copy CPU (`188.5%` writer CPU)** grew significantly, with the `push_packet_us p99` knee appearing between `16` (`665 µs`) and `24` (`10,447 µs`) streams.
> - **Low `dec%` does not guarantee headroom:** It does not rule out synchronization, surface management, host transfer, or decoder-feeding limits.
> - **`decode_e2e_us` semantics (`467–1,133 ms` `p50`):** Values reflect the full window from `TimestampTracker::push` to frame exit from the FFmpeg subprocess pipe (including FFmpeg internal buffering/DPB queue wait), and merit separate validation against capture-to-ready latency.
> - These observations are scoped to this hardware/software stack and motivate evaluating **in-process shared CUDA context (`NVDEC → CUDA IPC`)** rather than scaling subprocess count.

<details>
<summary><strong>Historical Benchmarks (Legacy v4 / v5 / v6 — HydraStream)</strong></summary>

#### 1. Synthetic / Local 1-to-N Fan-Out (`benchmark_fanout_v5.csv`)

[CSV](docs/assets/benchmark_fanout_v5.csv) · [PDF](docs/assets/benchmark_fanout_v5.pdf)

| Consumers | MediaMTX CPU | HydraStream CPU | MediaMTX RAM | HydraStream RAM | Avg / P95 Latency |
| :---: | :---: | :---: | :---: | :---: | :---: |
| **1** | 0.37% | 0.30% | 55.35 MB | 17.81 MB | 0.26 ms / 0.25 ms |
| **5** | 0.75% | 0.40% | 57.32 MB | 18.29 MB | 0.41 ms / 0.37 ms |
| **10** | 1.21% | 0.70% | 59.35 MB | 18.76 MB | 0.57 ms / 0.44 ms |
| **25** | 2.24% | 0.70% | 62.43 MB | 19.76 MB | 0.51 ms / 0.74 ms |
| **50** | 3.36% | 1.19% | 65.18 MB | 20.73 MB | 0.74 ms / 1.07 ms |

#### 2. High-Density Camera Scale Test (`100` → `377`, `benchmark_v4_2.csv`)

[CSV](docs/assets/benchmark_v4_2.csv) · [PDF](docs/assets/benchmark_v4_2.pdf)

| Target | Concurrency | Operational | Avg TTFF | CPU Total | RAM RSS | Media RX |
| :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| **100** | 50 | `100 / 100` | 626.5 ms | 19.77% | 32.39 MB | 87.52 Mbps |
| **200** | 50 | `200 / 200` | 635.2 ms | 42.54% | 57.95 MB | 170.12 Mbps |
| **300** | 50 | `300 / 300` | 806.7 ms | 63.49% | 62.48 MB | 237.89 Mbps |
| **377** | 20 | `373 / 377` | 826.4 ms | 72.18% | 79.35 MB | 264.62 Mbps |

#### 3. Sustained 377-Camera Stress Test (`benchmark_377_v6.csv`)

[CSV](docs/assets/benchmark_377_v6.csv) · [JSON](docs/assets/benchmark_377_v6.json)

| Run | Operational | Total FPS | CPU Total | RAM RSS | `/dev/shm` | Media RX |
| :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| **Rep 1** | `376 / 377` | 5,235.0 FPS | 75.05% | 262.13 MB | 3,005.80 MB | 259.47 Mbps |
| **Rep 2** | `366 / 377` | 5,092.6 FPS | 73.05% | 338.34 MB | 2,928.46 MB | 247.41 Mbps |
| **Rep 3** | `374 / 377` | 5,177.3 FPS | 73.13% | 336.19 MB | 2,987.13 MB | 258.74 Mbps |

</details>

---

## Known Limits & Roadmap

- **SHM v2 `SIGKILL` pin recovery:** A reader killed with `SIGKILL` cannot run `finally` / `_unpin_slot`, leaving `pin_count` incremented. Lease/TTL or owner-PID reclamation is planned.
- **Process-level Python overhead:** Each Python interpreter uses ~10.8–12 MB PSS. Production analytics should batch multiple cameras/models per worker process.
- **Zero-copy GPU decode path:** Current `FfmpegCuvid` backend copies decoded frames `GPU → stdout RAM → SHM`. Migrating to in-process `NVDEC → CUDA IPC` (VRAM-direct) is planned once Phase 2 numbers confirm the pipe bottleneck.
- **ARM64 validation:** Current validation target is `x86_64` + RTX 5090. ARM64 requires dedicated Acquire/Release validation on target hardware before claiming support.
- **CLI URL hardening:** Use UDS or environment variables (`HYDRA_DECODE_URL`, `HYDRA_CAM5_URL`) in production; avoid passing RTSP URLs with credentials via CLI flags (`hydra-engine stream --url`).
- **Chaos & fuzz testing:** Planned local RTSP `302` redirect SSRF checks, `TCP RST` recovery, and truncated H.264/H.265 fuzzing.

---

## Repository Structure

```text
HydraCore/
├── cmd/
│   └── hydrastream/              # Go Control Plane entrypoint
├── crates/
│   └── hydra-engine/             # Rust Data Plane Engine (Tokio, SHM, WSP, RTMP)
│       ├── src/
│       │   ├── control_api.rs    # UDS 0600 + SO_PEERCRED control API
│       │   ├── media/            # CompressedMediaHub (1:N Arc<[u8]> fan-out)
│       │   ├── frame/            # HydraFrame lazy shared decode manager
│       │   ├── codecs/           # H.264 / H.265 / FFmpeg Software & CUVID adapters
│       │   ├── shm_v2/           # SHM v2 pin/refcount ring buffer (8 slots, 64B aligned)
│       │   ├── rtsp/             # RTSP/TCP ingest + lock-free ingest_metrics.rs
│       │   ├── rtmp/             # Native RTMP push server (:1935)
│       │   ├── transport/        # Transport abstractions
│       │   ├── governor.rs       # Per-consumer FPS throttling
│       │   ├── shm.rs            # Legacy SHM v1 ring buffer
│       │   ├── wsp.rs            # Binary WebSocket Stream Protocol (:8085)
│       │   └── ffi.rs            # C-ABI FFI exports
│       └── examples/             # Real-camera harnesses (stage_c, stage_d, cam5)
├── internal/
│   ├── domain/                   # Pure DDD entities (zero net/http imports)
│   ├── ports/                    # Hexagonal interfaces
│   ├── application/              # Application services & hardware telemetry
│   └── adapters/                 # HTTP REST/Swagger, RTSP, GPU, logger, memory, NATS
├── sdk/python/hydrastream/
│   ├── reader_v2.py              # SHM v2 Python reader (pin/refcount, fail-closed)
│   ├── _shm_atomic.c             # C11 CAS atomic helper (ACQUIRE/RELEASE)
│   ├── _shm_atomic.so            # Compiled shared library
│   └── reader.py                 # Legacy v1 reader (deprecated)
├── benchmarks/
│   ├── bench.py                  # Unified SQLite benchmark CLI
│   ├── mediamtx_bench.yml        # MediaMTX Podman benchmark config
│   ├── cameras.local.txt         # Local camera URLs (chmod 0600, gitignored)
│   └── results.local.db          # SQLite benchmark database (chmod 0600, gitignored)
├── Makefile                      # Build, test & benchmark automation
├── README.md                     # English documentation
└── README.pt-BR.md               # Portuguese documentation
```

---

## Python SHM v2 Reader Example

Compile the mandatory C11 CAS helper once (if `_shm_atomic.so` is not already built):

```bash
gcc -O3 -Wall -Wextra -Werror -shared -fPIC \
  sdk/python/hydrastream/_shm_atomic.c \
  -o sdk/python/hydrastream/_shm_atomic.so
```

Consume decoded frames safely under slot pin/refcount with an independent `target_fps`:

```python
from hydrastream.reader_v2 import ShmV2Reader, ShmV2ClosedError, ShmV2GenerationChanged

with ShmV2Reader(shm_key="cam_entrance_01") as reader:
    last_epoch = None
    try:
        for meta, payload in reader.stream(target_fps=5.0):
            if last_epoch is not None and meta.stream_epoch != last_epoch:
                print(f"Stream epoch changed: {last_epoch} -> {meta.stream_epoch}")
            last_epoch = meta.stream_epoch
            # Process raw frame bytes (meta.width, meta.height, meta.pts, meta.dts, ...)
    except (ShmV2ClosedError, ShmV2GenerationChanged) as exc:
        print(f"Reattaching after lifecycle event: {exc}")
```

> *Legacy `SharedMemoryReader` (SHM v1) remains available in `sdk/python/hydrastream/reader.py` for compatibility only and is deprecated.*

---

## Control Plane REST API & Telemetry

- **Swagger UI:** `http://localhost:8080/swagger/` · **OpenAPI JSON:** `http://localhost:8080/swagger/doc.json`
- **Embedded WebCodecs Bench:** `http://localhost:8080/ui/`

| Method | Endpoint | Description |
| :--- | :--- | :--- |
| `GET` / `POST` | `/api/v1/streams` | List or register RTSP/video stream pipelines |
| `GET` / `DELETE` | `/api/v1/streams/{id}` | Inspect or stop a stream pipeline |
| `GET` | `/api/v1/streams/{id}/ingest` | Real-time RTSP/RTP ingestion telemetry |
| `PATCH` | `/api/v1/streams/{id}/consumers/{type}` | Update consumer target FPS or format |
| `GET` (WS) | `/api/v1/streams/{id}/wsp` | Binary WSP Annex-B WebSocket stream for WebCodecs |
| `POST` | `/whep/{stream_id}` | WebRTC HTTP Egress Protocol (WHEP) SDP negotiation |
| `GET` | `/api/v1/telemetry` & `/api/v1/telemetry/hardware` | Health, CPU/memory, GPU, and `/dev/shm` telemetry |
| `GET` | `/api/v1/telemetry/logs` & `/api/v1/telemetry/errors` | In-memory ring buffer logs and error breakdown |
| `GET` | `/healthz`, `/readyz`, `/metrics` | Kubernetes probes and Prometheus metrics |

---

## Quick Start & Commands

```bash
# Build & run unit tests (Go + Rust)
make test && make build

# Start Go Control Plane (:8080) + Rust WSP Engine (:8085)
make dev

# List or inspect benchmark runs stored in SQLite
python3 benchmarks/bench.py list
python3 benchmarks/bench.py list --stage phase2_real_decode
python3 benchmarks/bench.py show <run_id>
python3 benchmarks/bench.py compare <id_a> <id_b>

# Run Phase 2 real decode matrix (Software vs CUVID/NVDEC)
python3 benchmarks/bench.py decode --cameras 1,2,5 --warmup-sec 5 --measure-sec 20
```

> **Note on Rust release binary:** The Cargo workspace outputs the release binary at `target/release/hydra-engine`; copy it to `bin/hydra-engine` after compiling.

---

## Foundational Engineering & Literature

The Data Plane (`crates/hydra-engine`) draws directly from systems engineering references:

1. **Rust Atomics and Locks** (Mara Bos, O'Reilly) — Acquire/Release ordering, CAS loops without lost updates, cache-line alignment (`#[repr(align(64))]`), and lock-free counters (`Ordering::Relaxed`).
2. **The Linux Programming Interface** (Michael Kerrisk) — POSIX `shm_open`/`mmap`/`shm_unlink` lifecycle, pipe buffer limits (64 KB default), zombie prevention (`kill` + `wait`), and `SO_PEERCRED` UDS authentication.
3. **Systems Performance** (Brendan Gregg) — Active benchmarking, `CLOCK_MONOTONIC`, warm-up separation, and `PSS` (`smaps_rollup`) vs `RSS` accounting for shared memory.
4. **Effective Rust** (David Drysdale) — Type-safe state modeling, minimal lock scopes, and `pub(crate)` encapsulation.

---

## License

This project is licensed under the [MIT License](LICENSE).
