# HydraCore

> **Motor split-plane de alta performance para ingestão de mídia, fan-out 1:N e decode compartilhado sob demanda em Go & Rust — com SHM v2 zero-copy para visão computacional.**

[**English**](README.md) | [**Português do Brasil**]

[![License](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.23+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Rust](https://img.shields.io/badge/Rust-1.80+-000000?logo=rust&logoColor=white)](https://www.rust-lang.org/)
[![NVIDIA GPU](https://img.shields.io/badge/NVIDIA-NVDEC%20%7C%20NVENC%20%7C%20CUDA-76B900?logo=nvidia&logoColor=white)](https://developer.nvidia.com/)
[![Engine](https://img.shields.io/badge/Data%20Plane-hydra--engine%20%7C%20Tokio-orange)](crates/hydra-engine)

> **Alvo atual de validação:** Linux `x86_64` + NVIDIA GeForce RTX 5090 (32 GB VRAM).
> **Nome legado:** Originalmente desenvolvido como *HydraStream* — o Control Plane em Go e o pacote Python (`hydrastream`) preservam esse nome por compatibilidade enquanto a plataforma split-plane é organizada como **HydraCore**.

---

## O Problema

Em pipelines escaláveis de VMS e visão computacional, conectar múltiplos consumidores analíticos diretamente às câmeras gera três gargalos clássicos:

1. **Decodificação Redundante:** Cada worker decodifica H.264/H.265 por conta própria via OpenCV/FFmpeg, saturando CPU e memória de GPU.
2. **Conexões de Ingestão Duplicadas:** Vários consumidores abrem sessões RTSP repetidas contra câmeras ou relays, multiplicando banda e descritores de arquivo.
3. **Taxa de Quadros Sem Controle:** Modelos que precisam apenas de 1–5 FPS acabam decodificando e processando 15–30 FPS, desperdiçando 80–90% da computação.

---

## Arquitetura (Split-Plane)

O **HydraCore** separa rigorosamente controle do hot path de mídia:

- **Control Plane em Go (`HydraStream` `:8080`):** Ciclo de vida, API REST, autenticação, Swagger/OpenAPI, telemetria e controle IPC tipado via Unix Domain Sockets (`0600` + `SO_PEERCRED`). Sem decode ou FFmpeg no Go.
- **Data Plane em Rust (`hydra-engine` `:8085` e `:1935`):**
  - **Fan-out comprimido de ingestão única (`CompressedMediaHub`):** Uma conexão RTSP/TCP upstream alimenta N consumidores in-process via `Arc<[u8]>`, sem decode e com isolamento GOP-aware de consumidores lentos.
  - **Decode compartilhado sob demanda (`HydraFrame`):** O decoder só é criado quando entra o primeiro consumidor decodificado e é compartilhado por todos os consumidores com o mesmo `(source_id, pixel_format, resolution)`, com encerramento automático após janela de ociosidade.
  - **SHM v2 (`Pin/Refcount` + CAS Lock-Free):** Ring buffer POSIX de 8 slots alinhados a 64 bytes, máquina de estados `OPEN → CLOSING → CLOSED`, rastreamento de `generation` e `stream_epoch`, e descarte não-bloqueante no writer quando todos os slots estão pinados.
  - **RTSP / RTMP Push & WSP Binário:** Servidor RTMP push nativo (`:1935`), WebSocket binário WSP (`:8085`) para WebCodecs e transcoding NVENC sob demanda.
- **SDK Python Zero-Copy (`sdk/python/hydrastream/`):** `ShmV2Reader` apoiado por helper C11 CAS obrigatório e *fail-closed* (`_shm_atomic.so`, `__atomic_compare_exchange_n` com `ACQUIRE`/`RELEASE`). O leitor legado v1 (`SharedMemoryReader`) permanece temporariamente em depreciação.

```mermaid
flowchart TD
    subgraph Ingress [Ingestão]
        IPCam[Câmeras IP / RTSP]
        RTMP_Pub[OBS / Drones / RTMP Push :1935]
    end

    subgraph GoControl [Control Plane Go :8080]
        RESTRouter[API REST /api/v1 & Telemetria]
        MediaClient[MediaEngineClient]
    end

    subgraph RustData [Data Plane Rust - hydra-engine]
        RtspIngest[Ingestão RTSP/TCP + Telemetria Lock-Free]
        Hub[CompressedMediaHub - 1:N Arc Zero-Copy]
        FrameMgr[HydraFrame - Decoder Compartilhado]
        ShmV2[Ring Buffer SHM v2 - Pin/Refcount + CAS]
        WSPServer[Servidor WSP Binário :8085]
        RTMPServer[Servidor RTMP Push :1935]
    end

    subgraph Consumers [Consumidores]
        Web[Players WebCodecs / H.264 Legado]
        PyV2[Python ShmV2Reader + _shm_atomic.so]
        CV[Workers OpenCV / YOLO / Triton]
    end

    IPCam -->|RFC 2326 TCP| RtspIngest
    RTMP_Pub -->|RTMP Push| RTMPServer
    MediaClient -->|UDS 0600 + SO_PEERCRED| RustData
    RESTRouter --> MediaClient
    RtspIngest --> Hub
    RTMPServer --> Hub
    Hub -->|Passthrough Comprimido| WSPServer
    Hub -->|Sob Demanda| FrameMgr
    FrameMgr --> ShmV2
    WSPServer --> Web
    ShmV2 -->|target_fps independente| PyV2
    PyV2 --> CV
```

### Garantias de Engenharia

- **Higiene Estrita de Credenciais:** URLs e credenciais RTSP nunca são passadas via `argv` (`ps aux`), nunca aparecem em texto puro em logs e nunca vão ao Git. A lista local de câmeras e o banco SQLite de benchmarks ficam com permissão `0600` (gitignored).
- **Atomics Fail-Closed (SHM v2):** `reader_v2.py` nunca faz fallback silencioso para leitura/escrita não-atômica em Python puro; se `_shm_atomic.so` não existir, falha explicitamente.
- **Telemetria Lock-Free (`rtsp/ingest_metrics.rs`):** Rastreia gaps RTP via diferença modular `i16` (wrap `u16` e reset de SSRC), `rtp_packets_missing_estimate`, `incomplete_frames_dropped`, `depacketizer_errors`, `upstream_stalls`, `max_upstream_gap_ms`, `tcp_bytes_received` e ring limitado das últimas 16 épocas (`StreamEpoch`).
- **Filas Limitadas / Sem `panic!` no Hot Path:** Backpressure isolado por consumidor com descarte GOP-aware e propagação explícita via `Result`/`Option`.

---

## Benchmarks Validados em Câmeras Reais (`benchmarks/results.local.db`)

Todos os benchmarks recentes são orquestrados por [`benchmarks/bench.py`](benchmarks/bench.py) e gravados no SQLite local (`benchmarks/results.local.db`, `chmod 0600`, gitignored). Nenhuma credencial, IP ou path real é registrado no banco ou neste README.

### Perfis de Teste (Genéricos, Redigidos)

| Alias | Codec e Perfil | Resolução | FPS Medido | Bitrate | GOP |
| :--- | :--- | :---: | :---: | :---: | :---: |
| **CAM 1** | H.264 Main | `2688×1520` | ~15,3 FPS | ~3,36 Mbps | 30 (~2,0s) |
| **CAM 2** | HEVC Main | `2560×1440` | ~15,2 FPS | ~1,99 Mbps | 15 (~1,0s) |
| **CAM 3** | H.264 High | `352×240` | ~7,2 FPS | ~53 kbps | 14 (~1,9s) |
| **CAM 4** | H.264 Main | `960×1080` | ~30,2 FPS | ~1,07 Mbps | 60 (~2,0s) |
| **CAM 5** | H.264 High (LAN local) | `1280×720` | ~14,7–15,0 FPS | ~571 kbps | 30 (~2,0s) |

### Etapa B — Estabilidade de Ingestão (2 min) & Telemetria

Uma conexão RTSP/TCP por câmera, 15s de warm-up descartados, 120s de coleta (`CLOCK_MONOTONIC`), sem decode, correlacionada com `ss -tinH`:

| Câmera | Gaps RTP | Erros Depkt | Stalls (`max_gap`) | Retrans TCP | Reconexões | RSS | FDs |
| :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| **CAM 1** | 0 | 0 | 0 (`202 ms`) | 0 | 0 | `5,81 → 5,82 MB` | `10` |
| **CAM 2** | 1 (5 pkts est.) | 0 | 8 (`1354 ms`) | 0 | 0 | `5,62 → 5,65 MB` | `10` |
| **CAM 4** | 0 | 0 | 1 (`593 ms`) | 0 | 0 | `6,22 → 6,23 MB` | `10` |

*CAM 3 (amostra inicial): 0 reconexões, 0 descontinuidades, RSS `5,74 → 5,76 MB`, 10 FDs fixos.*

### Etapa C — Fan-Out Comprimido 1:N & Isolamento de Consumidor Lento

Uma única conexão RTSP/TCP upstream (confirmada externamente via `ss -tnp`), **zero decode**, validação de payload e 0 drops em todos os consumidores rápidos:

| Cenário | Consumidores | TCP Upstream | Decoder Ativo | CPU | RSS / PSS | Latência `p50 / p95 / p99` | Drops Lento |
| :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| **CAM 1** (`C1`) | 1 | `1` | `false` | 0,36% | `7,20 / 4,64 MB` | `31 / 54 / 215 µs` | — |
| **CAM 1** (`C4`) | 25 | `1` | `false` | **0,39%** | **`7,38 / 4,81 MB`** | **`44 / 70 / 342 µs`** | — |
| **CAM 1** (`C5`) | 10 + 1 lento | `1` | `false` | — | — | 10 rápidos: `450/450` | `380` (`max_q=7`) |
| **CAM 2 HEVC** (`C5`) | 25 + 1 lento | `1` | `false` | — | — | 25 rápidos: `450/450` | `381` (`max_q=7`) |

Escalar **CAM 1** de 1 para 25 consumidores acrescentou apenas **+0,03% de CPU** e **+176 KB de RSS** no total, mantendo `10` FDs fixos.

### Etapa D — Decode Compartilhado, Correção CAS no SHM v2 & Soak de 15 min (`D1–D5 v2`)

Comparativo entre `_pin_slot`/`_unpin_slot` não-atômico em Python puro e o helper C11 CAS (`_shm_atomic.so`, commit `e02c7fe`):

| Teste | Configuração | `writer_dropped_frames` | `crc_errors` / `invalid` | Decoders | PSS / FDs do Writer |
| :--- | :--- | :---: | :---: | :---: | :---: |
| **`D1_25r` (antes do CAS)** | 25 leitores Python (não-atômico) | **`66`** (lost update) | — | 1 | — |
| **`D1_25r` (pós-CAS)** | 25 leitores Python (`_shm_atomic.so`) | **`0`** | **`0 / 0`** | **1** | `1,22 MB / 4` |
| **`D3` (multi-FPS)** | 15 / 5 / 1 FPS (10s) | `0` | `0 / 0` | **1** | `14,2 / 5,0 / 1,0 FPS` |
| **`D5 v2` (soak 15 min)** | 4 leitores (15/5/1/4 FPS) + troca de epoch | **`0`** (`13.506/13.506`) | **`0 / 0`** | **1** | `1,64 MB / 4` |

O `D5 v2` confirmou **1 decoder compartilhado**, **0 retries de pin**, latência de publicação **`11 / 18 / 69 µs`** (`p50/p95/p99`) e `epoch_changes=1` observado por **4/4** leitores (inclusive o leitor lento de 1 FPS que pulou o primeiro keyframe pós-transição).

### Etapa E — Referência vs. MediaMTX v1.23.0 (CAM 1, 25 Consumidores)

| Sistema | TCP Upstream | Transporte Testado | CPU Servidor | PSS Servidor | FDs Servidor |
| :--- | :---: | :--- | :---: | :---: | :---: |
| **HydraCore (`CompressedMediaHub`)** | `1` | Fan-out zero-copy in-process | `0,39%` | `4,81 MB` | `10` |
| **MediaMTX v1.23.0 (Podman)** | `1` | Egress RTSP/TCP em loopback | `4,25%` | `55,31 MB` | `45` |

> **Ressalva metodológica:** A Etapa E **não** comparou dois servidores RTSP/TCP idênticos lado a lado. O HydraCore executou fan-out zero-copy em memória, enquanto o MediaMTX serializou e transmitiu fluxos RTSP/TCP completos para 25 clientes em loopback (custo dos clientes medido à parte: `2,32% CPU`, `24,32 MB PSS`). Ambos mantiveram `1` conexão upstream, `0` erros de cliente, Annex-B válido e isolamento do consumidor lento.

### Fase 1 — Diagnóstico de Periodicidade na CAM 5 Local

Medição de 180s (`2.700/2.700` frames, `15,00 FPS`, `0` perda RTP): comparando `hydracore_direct` vs `mediamtx_relay`, a ingestão `retina` RTSP/TCP e o pacing RTP bruto de 90 kHz se mostraram saudáveis (`p50 79–80 ms`, `p95 81–82 ms`). Quatro stalls curtos de `259–278 ms` na rodada direta se concentraram em uma única janela de 11s de jitter Wi-Fi (RTT `5,39 → 11,88 ms`, `0` retransmissões).

### Fase 2 — Matriz de Decode Real (`Software` vs. `CUVID`/NVDEC, Runs `#53–#64`)

Medição de 20s em regime estacionário após 5s de warm-up (`CLOCK_MONOTONIC`) na **RTX 5090** (VRAM ociosa de base `~24,1 GB`, `dec% = 0,0%`). Todos os **12/12 runs** concluíram com **`0` timeouts, `0` crashes, `0` drops no writer, `1` decoder compartilhado** e **`fallback_reason = None`** em todas as rodadas `FfmpegCuvid`:

| Câmera | Backend | Cons | Ingest / Decoded | FPS | `dec%` (NVDEC) | `ff_pss` | VRAM Máx | `push_packet_us` `p50 / p95 / p99` |
| :--- | :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| **CAM 1** (H.264 4MP) | `FfmpegSoftware` | 1 / 3 | `300/300` · `300/300` | `15,0` | `0,0%` | `408 / 425 MB` | `24.152 / 24.124 MB` | `579/708/805` · `582/700/861 µs` |
| **CAM 1** (H.264 4MP) | **`FfmpegCuvid`** | 1 / 3 | `300/300` · `300/300` | `15,0` | **`0,54 / 1,04%`** | **`313 / 319 MB`** | `24.708 / 24.685 MB` | **`359/515/632` · `334/505/580 µs`** |
| **CAM 2** (HEVC 2K) | `FfmpegSoftware` | 1 / 3 | `302/300` · `300/300` | `15,0` | `0,0%` | `491 / 474 MB` | `24.131 / 24.135 MB` | `533/1458/2315` · `517/685/1205 µs` |
| **CAM 2** (HEVC 2K) | **`FfmpegCuvid`** | 1 / 3 | `300/300` · `300/300` | `15,0` | **`0,74 / 1,04%`** | **`301 / 302 MB`** | `24.698 / 24.654 MB` | **`305/654/1363` · `318/631/1500 µs`** |
| **CAM 5** (H.264 720p) | `FfmpegSoftware` | 1 / 3 | `301/301` · `300/300` | `15,05 / 15,0` | `0,0%` | `140 / 136 MB` | `24.074 / 24.074 MB` | `66/88/107` · `64/87/114 µs` |
| **CAM 5** (H.264 720p) | **`FfmpegCuvid`** | 1 / 3 | `300/300` · `300/300` | `15,0` | `0,0%` | `182 / 182 MB` | `24.606 / 24.606 MB` | `63/82/106` · `61/81/102 µs` |

> **Principais conclusões:**
> - **Definição da métrica (`push_packet_us`):** Os valores acima medem **latência de submissão** (`push_packet`: enfileiramento no `stdin` + drenagem dos frames prontos + publicação no SHM), e **não** a latência real pacote-entra → mesmo-frame-sai. Como o FFmpeg roda de forma assíncrona com DPB, a latência real por frame (`decode_e2e_us`) é instrumentada à parte via `TimestampTracker::InputStamp::enqueued_at`.
> - **Por que 4MP/2K favorecem CUVID em RAM e 720p favorece Software:** O DPB (Decoded Picture Buffer) escala com `resolução × frames_de_referência`. Em 720p (`~1,38 MB/frame` NV12), o DPB em software é pequeno (`136–140 MB` PSS), então o custo fixo do contexto CUDA/CUVID (`~+532 MB` VRAM, `+42–46 MB` PSS) supera a economia. Em 4MP (`~6,13 MB/frame`) e 2K HEVC (`~5,53 MB/frame`), manter o DPB na VRAM reduz o PSS do FFmpeg de `408–491 MB` para **`301–319 MB`** e reduz o `p50` de `push_packet_us` em **~1,7×**.
> - **720p `dec% = 0,0%` e limite em escala:** Na CAM 5 CUVID, `dec% = 0,0%` indica que o backend executou corretamente (`fallback_reason = None`), com uso NVDEC abaixo da resolução de amostragem de 1s do `dmon` (sem implicar uso nulo de hardware). Em escala (muitas câmeras), o primeiro gargalo tende a aparecer na **banda de cópia NV12 GPU→RAM / overhead de pipes e processos**, antes de saturar o silício NVDEC da RTX 5090.
> - **Deadlock circular de pipe corrigido:** rodar `FfmpegCuvid` inicialmente travava quando `stdin.write_all` síncrono disputava com `stdout_thread` em canal `bounded(8)`. Mover `stdin` para uma thread dedicada (`bounded(32)`), drenar `stdout_rx` enquanto `stdin_tx` estiver cheio e dropar ambos os endpoints antes de `join()` em `shutdown()` resolveu os 12/12 runs sem nenhum drop.
> - **Nota sobre o harness:** `writer_cpu_pct` foi omitido desta tabela porque o `bench.py` lia `/proc/<pid>/stat` após o encerramento do processo (gerando valores negativos); corrigido em `benchmarks/bench.py` para as próximas execuções.

### Fase 3 — Escala Local Multi-Câmera (`4MP H.264 2688×1520 @ 15 FPS`, Runs `#65–#72`)

Streams Annex-B locais (`1 → 12` instâncias concorrentes de `FfmpegDecoder`, 3s de warm-up + 15s de regime estacionário, **0 erros, 0 crashes, 0 timeouts**). Todas as rodadas CUVID permaneceram estritamente em `FfmpegCuvid` (`fallback_reason = None`):

| Backend | Streams | FPS Agg | `dec%` (NVDEC) | Delta VRAM | `ff_pss` Total | `W_CPU` | `push_packet_us` `p50` | `decode_e2e_us` Real `p50` |
| :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| `FfmpegSoftware` | 1 | `16,67` | `0,0%` | `-7 MB` | `431,6 MB` | `1,74%` | `8 µs` | `1.400 ms` |
| `FfmpegSoftware` | 4 | `66,53` | `0,0%` | `+31 MB` | `1.650,2 MB` | `15,90%` | `10 µs` | `1.400 ms` |
| `FfmpegSoftware` | 8 | `132,53` | `0,0%` | `+64 MB` | `3.356,8 MB` | `38,11%` | `12 µs` | `1.533 ms` |
| `FfmpegSoftware` | 12 | `199,53` | `0,0%` | `+81 MB` | **`4.800,5 MB`** | **`63,42%`** | `24 µs` | **`1.467 ms`** |
| **`FfmpegCuvid`** | 1 | `17,27` | `0,68%` | `+648 MB` | `324,7 MB` | `1,60%` | `8 µs` | `800 ms` |
| **`FfmpegCuvid`** | 4 | `69,40` | `3,95%` | `+2.324 MB` | `1.228,9 MB` | `15,56%` | `9 µs` | `733 ms` |
| **`FfmpegCuvid`** | 8 | `138,33` | `3,16%` | `+4.594 MB` | `2.479,3 MB` | `47,99%` | `11 µs` | `733 ms` |
| **`FfmpegCuvid`** | 12 | **`207,40`** | **`5,85%`** | **`+6.872 MB`** | **`3.734,9 MB`** | **`78,28%`** | `11 µs` | **`800 ms`** |

> **O que isso provou:**
> - **O primeiro gargalo real é VRAM por contexto CUDA + overhead de pipe/host, NÃO o silício NVDEC:** Cada subprocesso FFmpeg CUVID consome **`~566–597 MB` de VRAM** (`+6,87 GB` em 12 streams H.264; `+18,11 GB` em 32 streams), enquanto o silício NVDEC fica em apenas **`5,85%` em 12 streams** e **`15,52%` em 32 streams**. Isso motivou o `CuvidBudget` RAII explícito (`HYDRA_MAX_CUVID_SESSIONS` + `HYDRA_MIN_CUVID_FREE_VRAM_MB`) com fallback transparente para Software em `DecoderBackendPolicy::Auto`.
> - **`decode_e2e_us` real é ~1,8–2,1× menor no CUVID** (`~733–800 ms` vs `~1,40–1,53 s` `p50` em H.264 4MP; `~467–600 ms` vs `~1,13–1,27 s` em HEVC 2K), reforçando por que `push_packet_us` (`8–24 µs`) não pode ser confundido com latência real pacote-entra → mesmo-frame-sai.
> - **Economia de RAM no host escala linearmente:** Em 12 streams, CUVID economiza **`~1,07 GB`** de `PSS` total do FFmpeg em H.264 4MP (`3.735 MB` vs `4.801 MB`) e **`~1,57 GB`** em HEVC 2K (`3.394 MB` vs `4.961 MB`).

### Fase 3b — HEVC 2K (`2560×1440 @ 15 FPS`, `#73–#80`) & Teto Alto H.264 4MP (`16–32`, `#81–#83`)

Medido com Ollama descarregado (`~1,53–1,58 GB` VRAM ociosa, **`~29,7 GB` livres**). **0 erros, 0 crashes, 0 timeouts** em todos os 11 runs:

| Perfil | Backend | Streams | FPS Agg | `dec%` | Delta VRAM | `ff_pss` Total | `W_CPU` | `push p99` | `e2e p50` Real |
| :--- | :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| **HEVC 2K** | `FfmpegSoftware` | 1 | `17,27` | `0,0%` | `+92 MB` | `449,1 MB` | `1,73%` | `25 µs` | `1.133 ms` |
| **HEVC 2K** | `FfmpegSoftware` | 12 | `206,67` | `0,0%` | `+55 MB` | **`4.961,0 MB`** | `62,87%` | `3.217 µs` | `1.133 ms` |
| **HEVC 2K** | **`FfmpegCuvid`** | 1 | `17,80` | `0,74%` | `+649 MB` | `345,0 MB` | `1,74%` | `23 µs` | `600 ms` |
| **HEVC 2K** | **`FfmpegCuvid`** | 4 | `71,67` | `5,21%` | `+2.426 MB` | `1.182,7 MB` | `15,87%` | `48 µs` | `467 ms` |
| **HEVC 2K** | **`FfmpegCuvid`** | 8 | `142,47` | `5,53%` | `+4.791 MB` | `2.342,8 MB` | `44,88%` | `89 µs` | `533 ms` |
| **HEVC 2K** | **`FfmpegCuvid`** | 12 | **`214,00`** | `5,70%` | `+7.160 MB` | **`3.394,0 MB`** | `77,06%` | **`406 µs`** | **`533 ms`** |
| **H.264 4MP** | **`FfmpegCuvid`** | 16 | `275,47` | `7,50%` | `+9.059 MB` | `5.072,9 MB` | `109,63%` | `665 µs` | `867 ms` |
| **H.264 4MP** | **`FfmpegCuvid`** | 24 | `390,33` | `11,81%` | `+13.590 MB` | `7.214,6 MB` | `141,47%` | `10.447 µs` | `800 ms` |
| **H.264 4MP** | **`FfmpegCuvid`** | **32** | **`482,87`** | **`15,52%`** | **`+18.108 MB`** | **`9.958,1 MB`** | **`188,49%`** | **`43.731 µs`** | **`1.000 ms`** |

> **Conclusão de escala alta e ressalvas (específico para esta RTX 5090 + driver + FFmpeg em subprocesso):**
> - Na RTX 5090, **32 streams 4MP H.264 simultâneos atingiram `482,87 FPS` agregados** com `15,52%` de NVDEC (`dec%`) reportado, enquanto **VRAM (`+18,11 GB` em 32 contextos)**, **RAM do host (`9,96 GB` PSS)** e **CPU de cópia em pipe (`188,5%`)** cresceram significativamente, com o joelho de `push_packet_us p99` entre `16` (`665 µs`) e `24` (`10.447 µs`) streams.
> - **`dec%` baixo não comprova folga total:** não exclui gargalos de sincronização, gerenciamento de superfícies, transferência ou alimentação do decoder.
> - **Semântica de `decode_e2e_us` (`467–1.133 ms` `p50`):** reflete a janela completa entre `TimestampTracker::push` e a saída do frame pelo pipe do subprocesso FFmpeg (incluindo buffering interno/espera em fila do DPB) e merece validação separada.
> - Essas observações valem para esta pilha de hardware/software e motivam avaliar **contexto CUDA compartilhado in-process (`NVDEC → CUDA IPC`)** em vez de apenas multiplicar subprocessos.

<details>
<summary><strong>Benchmarks Históricos (Legado v4 / v5 / v6 — HydraStream)</strong></summary>

#### 1. Fan-Out 1:N Local (`benchmark_fanout_v5.csv`)

[CSV](docs/assets/benchmark_fanout_v5.csv) · [PDF](docs/assets/benchmark_fanout_v5.pdf)

| Consumidores | CPU MediaMTX | CPU HydraStream | RAM MediaMTX | RAM HydraStream | Latência Méd / P95 |
| :---: | :---: | :---: | :---: | :---: | :---: |
| **1** | 0,37% | 0,30% | 55,35 MB | 17,81 MB | 0,26 ms / 0,25 ms |
| **5** | 0,75% | 0,40% | 57,32 MB | 18,29 MB | 0,41 ms / 0,37 ms |
| **10** | 1,21% | 0,70% | 59,35 MB | 18,76 MB | 0,57 ms / 0,44 ms |
| **25** | 2,24% | 0,70% | 62,43 MB | 19,76 MB | 0,51 ms / 0,74 ms |
| **50** | 3,36% | 1,19% | 65,18 MB | 20,73 MB | 0,74 ms / 1,07 ms |

#### 2. Escala de Alta Densidade (`100` → `377` Câmeras, `benchmark_v4_2.csv`)

[CSV](docs/assets/benchmark_v4_2.csv) · [PDF](docs/assets/benchmark_v4_2.pdf)

| Alvo | Concorrência | Operacionais | TTFF Méd | CPU Total | RAM RSS | Mídia RX |
| :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| **100** | 50 | `100 / 100` | 626,5 ms | 19,77% | 32,39 MB | 87,52 Mbps |
| **200** | 50 | `200 / 200` | 635,2 ms | 42,54% | 57,95 MB | 170,12 Mbps |
| **300** | 50 | `300 / 300` | 806,7 ms | 63,49% | 62,48 MB | 237,89 Mbps |
| **377** | 20 | `373 / 377` | 826,4 ms | 72,18% | 79,35 MB | 264,62 Mbps |

#### 3. Estresse Sustentado de 377 Câmeras (`benchmark_377_v6.csv`)

[CSV](docs/assets/benchmark_377_v6.csv) · [JSON](docs/assets/benchmark_377_v6.json)

| Run | Operacionais | FPS Total | CPU Total | RAM RSS | `/dev/shm` | Mídia RX |
| :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| **Rep 1** | `376 / 377` | 5.235,0 FPS | 75,05% | 262,13 MB | 3.005,80 MB | 259,47 Mbps |
| **Rep 2** | `366 / 377` | 5.092,6 FPS | 73,05% | 338,34 MB | 2.928,46 MB | 247,41 Mbps |
| **Rep 3** | `374 / 377` | 5.177,3 FPS | 73,13% | 336,19 MB | 2.987,13 MB | 258,74 Mbps |

</details>

---

## Limites Conhecidos & Roadmap

- **Recuperação de pin no SHM v2 após `SIGKILL`:** Um leitor morto por `SIGKILL` não executa `finally` / `_unpin_slot`, mantendo `pin_count` elevado. Está prevista recuperação por lease/TTL ou PID proprietário.
- **Overhead do interpretador Python:** Cada processo Python consome ~10,8–12 MB de PSS. Em produção, os analíticos devem agrupar várias câmeras/modelos por worker.
- **Decode zero-copy na GPU:** O backend `FfmpegCuvid` atual copia frames `GPU → stdout RAM → SHM`. A evolução para `NVDEC → CUDA IPC` in-process (direto na VRAM) será avaliada com os números da Fase 2.
- **Validação ARM64:** O alvo atual de validação é `x86_64` + RTX 5090. Suporte a ARM64 exige validação dedicada com atomics Acquire/Release no hardware alvo.
- **Hardening de CLI:** Em produção, use UDS ou variáveis de ambiente (`HYDRA_DECODE_URL`, `HYDRA_CAM5_URL`); evite passar URLs RTSP com credenciais em flags (`hydra-engine stream --url`).
- **Testes de caos e fuzzing:** Planejados testes locais de SSRF em redirect RTSP `302`, `TCP RST` e fuzzing de H.264/H.265 truncado.

---

## Estrutura do Repositório

```text
HydraCore/
├── cmd/
│   └── hydrastream/              # Entrypoint do Control Plane Go
├── crates/
│   └── hydra-engine/             # Data Plane em Rust (Tokio, SHM, WSP, RTMP)
│       ├── src/
│       │   ├── control_api.rs    # API de controle UDS 0600 + SO_PEERCRED
│       │   ├── media/            # CompressedMediaHub (fan-out 1:N Arc<[u8]>)
│       │   ├── frame/            # HydraFrame (decode compartilhado sob demanda)
│       │   ├── codecs/           # Adaptadores H.264 / H.265 / FFmpeg SW & CUVID
│       │   ├── shm_v2/           # SHM v2 pin/refcount (8 slots, alinhado a 64B)
│       │   ├── rtsp/             # Ingestão RTSP/TCP + ingest_metrics.rs lock-free
│       │   ├── rtmp/             # Servidor RTMP push nativo (:1935)
│       │   ├── transport/        # Abstrações de transporte
│       │   ├── governor.rs       # Throttling de FPS por consumidor
│       │   ├── shm.rs            # SHM v1 legado
│       │   ├── wsp.rs            # WebSocket Stream Protocol binário (:8085)
│       │   └── ffi.rs            # Exportação C-ABI FFI
│       └── examples/             # Harnesses de câmeras reais (stage_c, stage_d, cam5)
├── internal/
│   ├── domain/                   # Entidades DDD puras (zero net/http)
│   ├── ports/                    # Interfaces Hexagonais
│   ├── application/              # Serviços de aplicação e telemetria de hardware
│   └── adapters/                 # REST/Swagger, RTSP, GPU, logger, memory, NATS
├── sdk/python/hydrastream/
│   ├── reader_v2.py              # Leitor Python SHM v2 (pin/refcount, fail-closed)
│   ├── _shm_atomic.c             # Helper C11 CAS (ACQUIRE/RELEASE)
│   ├── _shm_atomic.so            # Biblioteca compartilhada compilada
│   └── reader.py                 # Leitor v1 legado (depreciado)
├── benchmarks/
│   ├── bench.py                  # CLI unificada de benchmarks em SQLite
│   ├── mediamtx_bench.yml        # Config do MediaMTX no Podman
│   ├── cameras.local.txt         # URLs locais das câmeras (0600, gitignored)
│   └── results.local.db          # Banco SQLite de resultados (0600, gitignored)
├── Makefile                      # Automação de build, testes e benchmarks
├── README.md                     # Documentação em inglês
└── README.pt-BR.md               # Documentação em português
```

---

## Exemplo Python — Leitor SHM v2

Compile o helper C11 CAS obrigatório uma vez (caso `_shm_atomic.so` ainda não exista):

```bash
gcc -O3 -Wall -Wextra -Werror -shared -fPIC \
  sdk/python/hydrastream/_shm_atomic.c \
  -o sdk/python/hydrastream/_shm_atomic.so
```

Consuma frames decodificados sob `pin/refcount` com `target_fps` independente:

```python
from hydrastream.reader_v2 import ShmV2Reader, ShmV2ClosedError, ShmV2GenerationChanged

with ShmV2Reader(shm_key="cam_entrance_01") as reader:
    last_epoch = None
    try:
        for meta, payload in reader.stream(target_fps=5.0):
            if last_epoch is not None and meta.stream_epoch != last_epoch:
                print(f"Mudança de época do stream: {last_epoch} -> {meta.stream_epoch}")
            last_epoch = meta.stream_epoch
            # Processe os bytes brutos (meta.width, meta.height, meta.pts, meta.dts, ...)
    except (ShmV2ClosedError, ShmV2GenerationChanged) as exc:
        print(f"Reconectando após evento de ciclo de vida: {exc}")
```

> *O `SharedMemoryReader` legado (SHM v1) continua disponível em `sdk/python/hydrastream/reader.py` apenas para compatibilidade e está depreciado.*

---

## API REST & Telemetria (Control Plane)

- **Swagger UI:** `http://localhost:8080/swagger/` · **OpenAPI JSON:** `http://localhost:8080/swagger/doc.json`
- **Bancada WebCodecs Embutida:** `http://localhost:8080/ui/`

| Método | Endpoint | Descrição |
| :--- | :--- | :--- |
| `GET` / `POST` | `/api/v1/streams` | Listar ou registrar pipelines RTSP/vídeo |
| `GET` / `DELETE` | `/api/v1/streams/{id}` | Inspecionar ou encerrar um pipeline |
| `GET` | `/api/v1/streams/{id}/ingest` | Telemetria RTSP/RTP em tempo real |
| `PATCH` | `/api/v1/streams/{id}/consumers/{type}` | Ajustar FPS alvo ou formato de um consumidor |
| `GET` (WS) | `/api/v1/streams/{id}/wsp` | Stream WebSocket binário WSP Annex-B para WebCodecs |
| `POST` | `/whep/{stream_id}` | Negociação SDP WHEP (WebRTC Egress) |
| `GET` | `/api/v1/telemetry` & `/api/v1/telemetry/hardware` | Saúde, CPU/memória, GPU e `/dev/shm` |
| `GET` | `/api/v1/telemetry/logs` & `/api/v1/telemetry/errors` | Logs em ring buffer e contagem de erros |
| `GET` | `/healthz`, `/readyz`, `/metrics` | Probes Kubernetes e métricas Prometheus |

---

## Quick Start & Comandos

```bash
# Compilar e rodar testes unitários (Go + Rust)
make test && make build

# Subir Control Plane Go (:8080) + Engine WSP Rust (:8085)
make dev

# Listar ou inspecionar runs de benchmark no SQLite
python3 benchmarks/bench.py list
python3 benchmarks/bench.py list --stage phase2_real_decode
python3 benchmarks/bench.py show <run_id>
python3 benchmarks/bench.py compare <id_a> <id_b>

# Executar matriz de decode real da Fase 2 (Software vs CUVID/NVDEC)
python3 benchmarks/bench.py decode --cameras 1,2,5 --warmup-sec 5 --measure-sec 20
```

> **Nota sobre o binário release em Rust:** O workspace Cargo gera o binário em `target/release/hydra-engine`; copie-o para `bin/hydra-engine` após compilar.

---

## Base de Engenharia & Literatura

O Data Plane (`crates/hydra-engine`) aplica diretamente conceitos de engenharia de sistemas:

1. **Rust Atomics and Locks** (Mara Bos, O'Reilly) — ordenação Acquire/Release, loops CAS sem *lost update*, alinhamento de cache (`#[repr(align(64))]`) e contadores lock-free (`Ordering::Relaxed`).
2. **The Linux Programming Interface** (Michael Kerrisk) — ciclo de vida POSIX `shm_open`/`mmap`/`shm_unlink`, limite de buffer de pipe (64 KB), prevenção de processos zumbis (`kill` + `wait`) e autenticação `SO_PEERCRED` em UDS.
3. **Systems Performance** (Brendan Gregg) — benchmarking ativo, `CLOCK_MONOTONIC`, separação de warm-up e uso de `PSS` (`smaps_rollup`) vs `RSS` para memória compartilhada.
4. **Effective Rust** (David Drysdale) — modelagem de estado via tipos, escopo mínimo de locks e encapsulamento `pub(crate)`.

---

## Licença

Este projeto é licenciado sob a [Licença MIT](LICENSE).
