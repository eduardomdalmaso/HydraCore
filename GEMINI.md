# HydraStream & HydraForge Project Guidelines (GEMINI.md)

Este documento define a arquitetura, design system, catálogo de skills, pipelines de dados/IA, rotinas de testes, validação rigorosa de parâmetros e protocolo de auto-reparo do ecossistema **HydraStream** (Control Plane & Ingestão Zero-Copy) e **HydraForge** (Estúdio de Treinamento YOLO).

---

## 0. Arquitetura Split-Plane & Limites Invioláveis do Ecossistema

O ecossistema Hydra opera em 4 planos com responsabilidades atômicas:

1. **Data Plane / Motor de Mídia (HydraStream :8080 & Motor Rust hydra-engine :8085):** Exclusivo para descoberta ONVIF WS-Discovery, probing, ingestão RTSP TCP RFC 2326, snapshots e streaming WSP (WebSocket Stream Protocol) binário com aceleração NVENC dinâmica para H.265 em GPUs NVIDIA, além de buffer Zero-Copy `/dev/shm` e CUDA IPC.
2. **Control Plane (HydraVMS :8083):** Exclusivo para PostgreSQL (câmeras, pastas, usuários, RBAC, layouts, perfis de gravação e workflows). **PROIBIDO** conter processamento de vídeo ou FFmpeg.
3. **Analytics Plane (HydraForge :8081):** Treinamento YOLO, autotuning e compilação TensorRT na RTX 5090.
4. **Curation Plane (HydraVault :8082):** Curadoria e auto-rotulagem de datasets com SAM 2.

---

## 1. Filosofia de Engenharia e Estrutura Arquitetural

O projeto segue estritamente a **Arquitetura Hexagonal (Ports & Adapters)** combinada com **Domain-Driven Design (DDD)**:

```text
hydrastream
├── cmd/                          # Entrypoints principais dos binários
├── internal/
│   ├── domain/                   # Entidades puras e regras de negócio (ZERO imports de infra/HTTP)
│   ├── ports/                    # Interfaces de entrada (Driving) e saída (Driven)
│   ├── application/              # Casos de uso e orquestração de serviços
│   └── adapters/
│       ├── primary/http/         # Controladores REST, Telemetria e WebSockets
│       └── secondary/
│           ├── ingest/           # Adaptador RFC 2326 RTSP / TCP RTP
│           ├── gpu/              # Detector de hardware GPU (NVIDIA RTX 5090 / CUDA 13.3)
│           ├── logger/           # Ring Buffer em memória para logs e erros
│           ├── memory/           # Repositório thread-safe em memória
│           ├── nats/             # Publicador NATS JetStream
│           ├── onvif/            # Scanner WS-Discovery e SOAP ONVIF
│           ├── vmd/              # Detector de movimento por grade de células
│           └── shm/              # Gerenciador de memória compartilhada POSIX (/dev/shm)
├── crates/hydra-engine/          # Motor Data Plane em Rust (Lock-free Ring Buffer & Governor)
└── sdk/python/                   # SDK Python Zero-Copy para analíticos
```

### Regras Inquebráveis de Backend:
1. **Pureza do Domínio:** O pacote `internal/domain/` **NUNCA** deve importar pacotes de infraestrutura como `net/http`, `database/sql` ou bibliotecas externas de rede.
2. **Concorrência Segura:** Toda sessão de stream ou worker é isolada com `context.WithCancel` e sincronizada via ponteiros atômicos (`sync/atomic`) e `sync.RWMutex`.
3. **Hardware Acceleration:** Prioridade máxima para Zero-Copy (`/dev/shm` no CPU e `CUDA IPC` na VRAM da GPU NVIDIA).
4. **Modularidade e Limite de Linhas Backend (Go & Rust):** Arquivos de implementação Go e Rust devem ser mantidos enxutos e modulares (meta de <= 200-250 linhas, teto absoluto de 350 linhas). Módulos que crescem devem ser decompostos em submódulos coesos (ex: `rtmp/`, `transport/`), e testes extensos extraídos para diretórios `tests/` ou arquivos `_test.go`.

---

## 2. Design System & Estilo Visual (Clean Slate Dark / High-Tech HUD)

O frontend adota o design system oficial Clean Slate Dark (espelhado do **HydraVMS**):

### Tokens e Cores Primárias:
- **Fundo Principal & Superfícies:** `#07080c` (Main Background), `#0e1117` (Surface), `#14171d` (Elevated Cards).
- **Cores de Ação e Destaque:**
  - Primário / Ações: `#ff5e3a` (Laranja HUD / Ações Primárias)
  - Bordas Sutis: `rgba(255, 255, 255, 0.06)`
  - Textos Principais: `#ffffff` (Títulos & Dados), `#8b94a0` (Muted / Labels)
- **Status LEDs Universais (Neon Dots sem texto ao lado):**
  - Online / Ingestão Ativa: `#00ff9d` (Verde neon com glow)
  - Fan-Out / Gravação: `#00f0ff` (Azul neon pulsante)
  - Alerta / Buffer Alto: `#fcee0a` (Amarelo cyber neon)
  - Queda / Erro: `#ff003c` (Vermelho magenta neon)
- **Tipografia Modular:** Google Fonts (`Roboto` / `Inter` para interface e `JetBrains Mono` para métricas, IDs, offsets e FPS).

### ⚠️ Regras Estritas de Frontend & UI Standards:
- **Modularidade & Coesão:** Componentes `.vue`/`.jsx` até 150 linhas (teto de 200 linhas para views complexas), composables/lógica `.ts` até 100-120 linhas; dicionários `locales/` e `types/` livres.
- **Proibição Absoluta de Emojis em Listas e Dropdowns:** Nunca usar emojis dentro de `<select>`, `<option>`, dropdowns, tabelas ou listas em nenhum projeto.
- **Nomenclatura Concisa & HUD:** Rótulos atômicos (`INGESTAO`, `CONSUMIDORES`, `CODEC`, `RESOLUCAO`, `FPS`, `BITRATE`, `SHM BUFFER`).
- **Botões de Confirmação:** O texto do botão de confirmação e salvamento é estritamente **`SALVAR`**.

---

## 3. Catálogo de Skills & Ecossistema Ultralytics

O projeto possui integração direta com as skills oficiais de IA e UI localizadas em `.agents/skills/`:

| Skill | Finalidade |
| :--- | :--- |
| **`stream-ui`** | Design system Clean Slate Dark, tokens, tipografia (`Roboto`/`JetBrains Mono`), layout e componentes modulares (< 100 linhas). |
| **`validate-project`** | Executa auditoria de conformidade DDD, contagem de linhas web e testes unitários. |
| **`yolo`** | Router principal de comandos e CLI Ultralytics. |
| **`yolo-models`** | Guia de arquiteturas: YOLOv8, YOLO11, YOLO26 (Nano a XLarge) e variantes (`detect`, `segment`, `pose`, `obb`). |
| **`yolo-training`** | Hiperparâmetros, otimizadores (`AdamW`/`SGD`), batch size dinâmico, AMP FP16/BF16 e callbacks. |
| **`yolo-datasets`** | Estruturas de `data.yaml`, classes, splits train/val e anotações. |
| **`yolo-tuning`** | Otimização de hiperparâmetros por algoritmos genéticos e Ray Tune. |
| **`yolo-inference`** | Predição de alta velocidade, tracking e streaming de vídeo. |
| **`yolo-export`** | Compilação e exportação para **TensorRT (`.engine`)**, **ONNX**, FP16 e quantização INT8. |

---

## 4. Pipeline de Ingestão e Treinamento de Modelos

```text
[ Câmera IP / RTSP ]
        │
        ▼ (RFC 2326 TCP Demuxing)
[ HydraStream Ingest Engine ]
        │
        ▼ (Zero-Copy Ring Buffer /dev/shm - 8.46 GB/s)
[ Pipeline Fan-Out & FPS Governor ]
   ├──► [ Consumidor Analítico YOLO (2 FPS) ]
   └──► [ Active Learning / Dataset Collection ]
              │
              ▼ (Treinamento na RTX 5090 via HydraForge)
        [ Ultralytics PyTorch Training Loop ]
              │
              ▼ (Exportação 1-Clique)
        [ TensorRT Engine (.engine) / ONNX ]
              │
              ▼
        [ Inferência Ultrarrápida a 18.500+ FPS ]
```

---

## 5. Validação de Parâmetros e Restrições de Domínio

Antes de qualquer execução ou persistência, os seguintes limites devem ser validados:

1. **Parâmetros de Stream:**
   - `stream_id`: Obrigatório, alfanumérico e underscores (ex: `cam_entrance_01`).
   - `ingest_fps`: Entre `1.0` e `120.0` FPS.
   - `target_fps` por consumidor: Entre `0.1` e `60.0` FPS.
2. **Parâmetros de Treinamento YOLO:**
   - `epochs`: Inteiro positivo entre `1` e `1000`.
   - `imgsz`: Múltiplo de 32 (ex: `640`, `1280`, `1920`).
   - `device`: Identificador CUDA válido (`0`, `cuda:0` ou `cpu`).
   - `batch`: `-1` (Auto-batch) ou potências de 2 (`8`, `16`, `32`, `64`).

---

## 6. Bateria de Testes e Benchmarks Físicos

Todos os comandos de validação são automatizados via `Makefile`:

```bash
# Executa todos os testes unitários e de concorrência (Go & Rust)
make test

# Executa o benchmark de throughput de memória compartilhada POSIX SHM em Rust
make benchmark

# Executa a comparação em hardware real: Tradicional vs HydraStream CPU vs GPU RTX 5090
make benchmark-compare

# Inicia o servidor em modo de desenvolvimento (Go + Rust WSP Engine)
make dev

# Inicia o servidor Rust WSP standalone
make wsp-server

# Publica fluxo RTSP de teste
make stream-sample
```

---

## 7. Protocolo de Auto-Reparo & Validação Pós-Prompt (Self-Healing Rules)

Ao final de **qualquer modificação de código**, o agente deve obrigatoriamente executar o seguinte checklist de auto-reparo antes de concluir:

```bash
# 1. Auditoria de Limite de Linhas Backend (Go & Rust <= 350 teto)
wc -l crates/hydra-engine/src/*.rs crates/hydra-engine/src/*/*.rs 2>/dev/null | awk '$2 != "total" && $2 !~ /tests/ && $1 > 350 { print "VIOLATION RUST: " $2 " has " $1 " lines (>350)" }'

# 2. Auditoria de Pureza DDD (Nenhum import de net/http no domínio)
grep -rn "net/http" internal/domain/ && echo "VIOLAÇÃO DDD: Remova net/http do domínio!"

# 3. Compilação e Testes Automatizados
make test && make build

# 4. Sincronização da Documentação
# Garantir que README.md (Inglês) e README.pt-BR.md (Português) estejam 100% atualizados.
```

Se qualquer etapa falhar, o código deve ser corrigido imediatamente antes de prosseguir.

---

## 8. Restrições Operacionais, Hardware & Segurança Local

- **Alvo atual de validação:** `x86_64` + NVIDIA RTX 5090 (32 GB VRAM). **Não** introduza ressalvas ou bloqueadores de ARM64 sem solicitação explícita do usuário; caso ARM64 volte ao escopo no futuro, o SDK Python exige primitivas atômicas Acquire/Release adequadas e validação nessa arquitetura.
- **Segurança de Credenciais RTSP:** Nunca imprima, grave em logs/JSON/DB, envie ao Git ou passe credenciais RTSP em argumentos de CLI (`argv` / `ps aux`). Mantenha `benchmarks/cameras.local.txt` e `benchmarks/results.local.db` com permissão `0600` (gitignored), sempre mascare URLs (`rtsp://***@...`) e passe URLs via variáveis de ambiente (`HYDRA_DECODE_URL`, `HYDRA_CAM5_URL`) ou UDS.
- **Benchmarks Longos (Economia de Tokens):** Não execute benchmarks longos dentro da conversa sem necessidade. Prefira fornecer comandos reproduzíveis para o usuário rodar no próprio terminal e analisar os resultados no SQLite (`benchmarks/results.local.db`) quando concluir.
- **Caminho de Build Rust:** O binário release do workspace é gerado em `target/release/hydra-engine` (e não em `crates/hydra-engine/target/release/`); copie-o para `bin/hydra-engine` após compilar.
- **Protocolo SHM v2 (Python):** Nunca faça fallback silencioso para leitura/escrita não-atômica em Python puro. O helper C CAS `sdk/python/hydrastream/_shm_atomic.so` é obrigatório (fail-closed).
- **Invariantes SHM v2 Lease (`flock` + `SIGKILL`):**
  - Handshake `slot_state ↔ pinned_mask` exige **`SeqCst`** nos dois lados (padrão Dekker/Store-Buffering); `AcqRel`/`Acquire` isolados não bastam. Unpin pode permanecer `Release`.
  - Ao adquirir lease, sonde `flock(LOCK_EX | LOCK_NB)` diretamente em `0..MAX_LEASE_READERS` (não confie só em `state == FREE`, senão entradas `ACTIVE` com `pinned_mask == 0` vazam após `SIGKILL` → `LeaseTableFull`).
  - Em Python, `O_CLOEXEC`/`set_inheritable(False)` **não** fecha FD em `fork()` sem `exec()`; mantenha `os.register_at_fork(after_in_child=...)` via `weakref.ref` no `reader_v2.py`.
  - `.leases` ausente é fail-closed (`allow_legacy_unleased=False`) e `LeaseTableFull` retorna erro explícito.
- **Decoder FFmpeg & Budgets de Admissão:**
  - **Proibido** `try_send` com descarte silencioso na `stdout_thread`: o `rawvideo` não carrega headers/timestamps e um único drop desalinha o `TimestampTracker` (PTS/DTS) até troca de epoch.
  - Mantenha `stdin` em thread dedicada (`stdin_thread`), drene `stdout_rx` sob backpressure e faça `drop` dos dois lados dos canais antes de `join()` no `shutdown()` para evitar deadlock circular de pipes.
  - `SoftwareBudget` deve ler **`MemAvailable`** em `/proc/meminfo` (nunca `MemFree` nem `load average` isolado) com teto por `available_parallelism()`; `CuvidBudget` deve limitar sessões/VRAM via lease RAII (não decidir apenas por resolução).
- **Portabilidade Windows (`x86_64`) & Ambiente Conda:**
  - No Windows, `lease.rs` e `reader_v2.py` usam `LockFileEx`/`UnlockFileEx` (em vez de `flock`), `control_api.rs` usa TCP loopback (`127.0.0.1`), `ffmpeg_budget.rs` e `shm_windows.go` usam `GlobalMemoryStatusEx`, e o helper atômico é `_shm_atomic.dll`.
  - No `conda-forge`, use o pacote **`gcc`** (nunca `m2w64-gcc`, obsoleto) para compilar `_shm_atomic.dll` via `scripts/setup_conda_win.ps1`.
  - Em `internal/adapters/secondary/vault`, checks de permissão POSIX `0600` são protegidos por `runtime.GOOS != "windows"` (pois `fi.Mode().Perm()` retorna `0666` no Windows).
- **RTSP Relay Ingest (`rtsp/relay_ingest.rs`) & Benchmarks MediaMTX:**
  - Sempre aplicar `percent_decode` em `username`/`password` extraídos via `url::Url` antes do MD5 do Digest Auth, enviar `Authorization: Digest` em `DESCRIBE`, `SETUP` e `PLAY`, preservar `parsed.query()` na URI de `DESCRIBE`/`PLAY` (mantendo `base_uri` sem query string para o `SETUP`), e só publicar `sdp_out` após confirmar `RTSP/1.0 200` (encaminhando também bytes RTP residuais após `\r\n\r\n` na resposta do `PLAY`).
  - Em leitores SHM v1 (`e2e_soak_win.py`), aguardar os 4 bytes mágicos `b"RDYH"` (`0x48594452` LE) antes de abrir `StreamConsumer` (nunca confiar apenas em `st_size >= 64`).
  - Reutilizar `crates/hydra-engine/src/reconnect.rs` (`ReconnectPolicy` `0.5s→30s ±20%`, `global_reconnect_semaphore(4)` liberado antes do streaming RTP, `READ_TIMEOUT = 10s` e `LowBitrateWatchdog` `<1 KB/s` por `10s`) em ingestões RTSP/ONVIF e RTMP. Para testes determinísticos rápidos, injetar `RelayIngestConfig` (`tests/relay_reconnect_tests.rs`).
  - No MediaMTX `v1.23.0`, incluir `paths: all_others: {}` para permitir publicação RTSP dinâmica (`400 Bad Request` sem isso).
  - Nunca considerar uma corrida de benchmark RTSP válida no SQLite sem checar `alive_readers_end == consumers` (e, para MediaMTX, `api_readers_end >= consumers` e `delta_bytes_sent_mb > 0`).
  - Centralizar variáveis Windows/Linux em `benchmarks/bench_config.py` e helpers em `benchmarks/bench_common.py`; para múltiplos fluxos reais usar `hydra-engine relay-multi --config benchmarks/streams.local.txt` (nunca passar credenciais em `argv`).
