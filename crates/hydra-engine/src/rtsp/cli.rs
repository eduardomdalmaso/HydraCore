use std::io::Write;

pub fn run_probe(args: &[String]) {
    let mut url = String::new();
    let mut i = 0;
    while i < args.len() {
        if (args[i] == "--url" || args[i] == "-u") && i + 1 < args.len() {
            url = args[i + 1].clone();
            i += 1;
        }
        i += 1;
    }
    if url.is_empty() {
        eprintln!("Usage: hydra-engine probe --url <rtsp_url>");
        std::process::exit(1);
    }
    let rt = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .expect("Failed to build Tokio runtime");
    rt.block_on(async {
        match crate::rtsp::probe_url(&url).await {
            Ok(res) => {
                let json = serde_json::to_string_pretty(&res).unwrap_or_default();
                println!("{}", json);
            }
            Err(e) => {
                eprintln!("Probe error: {}", e);
                std::process::exit(1);
            }
        }
    });
}

pub fn run_snapshot(args: &[String]) {
    let mut url = String::new();
    let mut out_path = String::new();
    let mut i = 0;
    while i < args.len() {
        if (args[i] == "--url" || args[i] == "-u") && i + 1 < args.len() {
            url = args[i + 1].clone();
            i += 1;
        } else if (args[i] == "--out" || args[i] == "-o") && i + 1 < args.len() {
            out_path = args[i + 1].clone();
            i += 1;
        }
        i += 1;
    }
    if url.is_empty() {
        eprintln!("Usage: hydra-engine snapshot --url <rtsp_url> [--out <output_path>]");
        std::process::exit(1);
    }
    let rt = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .expect("Failed to build Tokio runtime");
    rt.block_on(async {
        match crate::rtsp::capture_snapshot_native(&url, 8).await {
            Ok(jpeg_bytes) => {
                if !out_path.is_empty() {
                    if let Some(parent) = std::path::Path::new(&out_path).parent() {
                        let _ = std::fs::create_dir_all(parent);
                    }
                    if let Err(e) = std::fs::write(&out_path, &jpeg_bytes) {
                        eprintln!("Failed to write snapshot to '{}': {}", out_path, e);
                        std::process::exit(1);
                    }
                    println!("Snapshot captured successfully ({} bytes) -> {}", jpeg_bytes.len(), out_path);
                } else {
                    let _ = std::io::stdout().write_all(&jpeg_bytes);
                }
            }
            Err(e) => {
                eprintln!("Snapshot error: {}", e);
                std::process::exit(1);
            }
        }
    });
}

pub fn run_stream(args: &[String]) {
    let mut url = String::new();
    let mut i = 0;
    while i < args.len() {
        if (args[i] == "--url" || args[i] == "-u") && i + 1 < args.len() {
            url = args[i + 1].clone();
            i += 1;
        }
        i += 1;
    }
    if url.is_empty() {
        url = std::env::var("HYDRA_RTSP_URL").unwrap_or_default();
    }
    if url.is_empty() {
        eprintln!("Usage: HYDRA_RTSP_URL=<rtsp_url> hydra-engine stream");
        std::process::exit(1);
    }
    let rt = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .expect("Failed to build Tokio runtime");
    rt.block_on(async {
        if let Err(e) = crate::rtsp::run_stream_pipe(&url).await {
            eprintln!("Stream pipe error: {}", e);
            std::process::exit(1);
        }
    });
}

pub fn run_relay(args: &[String]) {
    let mut source_url = String::new();
    let mut stream_id = "cam101".to_string();
    let mut port: u16 = 8554;

    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--url" | "-u" | "--source" => {
                if i + 1 < args.len() {
                    source_url = args[i + 1].clone();
                    i += 1;
                }
            }
            "--id" => {
                if i + 1 < args.len() {
                    stream_id = args[i + 1].clone();
                    i += 1;
                }
            }
            "--port" | "-p" => {
                if i + 1 < args.len() {
                    port = args[i + 1].parse().unwrap_or(8554);
                    i += 1;
                }
            }
            _ => {}
        }
        i += 1;
    }

    if source_url.is_empty() {
        eprintln!("Usage: hydra-engine relay --source <rtsp_url> [--id <stream_id>] [--port 8554]");
        std::process::exit(1);
    }

    let rt = tokio::runtime::Builder::new_multi_thread()
        .enable_all()
        .build()
        .expect("Failed to build Tokio runtime for RTSP Relay");

    rt.block_on(async move {
        let addr = format!("0.0.0.0:{}", port).parse().expect("Invalid RTSP port");
        let manager = crate::rtsp::RtspRelayManager::new();
        let server = crate::rtsp::RtspServer::new(addr, manager.clone());

        let (sdp_tx, sdp_rx) = tokio::sync::oneshot::channel();
        let (pkt_tx, _) = tokio::sync::broadcast::channel(512);

        let ingest_url = source_url.clone();
        let p_tx = pkt_tx.clone();
        tokio::spawn(async move {
            if let Err(e) = crate::rtsp::run_relay_ingest(ingest_url, p_tx, sdp_tx).await {
                eprintln!("❌ [Relay Ingest Error] {}", e);
            }
        });

        match sdp_rx.await {
            Ok(sdp) => {
                let tx = manager.register(stream_id.clone(), sdp);
                let mut fwd_rx = pkt_tx.subscribe();
                tokio::spawn(async move {
                    while let Ok(pkt) = fwd_rx.recv().await {
                        let _ = tx.send(pkt);
                    }
                });
                println!("🚀 [HydraStream RTSP Relay] Clean stream ready at rtsp://0.0.0.0:{}/{}", port, stream_id);
            }
            Err(_) => {
                eprintln!("❌ Failed to receive SDP from source camera");
            }
        }

        if let Err(e) = server.run().await {
            eprintln!("❌ [RTSP Server Error] {}", e);
        }
    });
}

/// Runs multiple RTSP relays inside a single `RtspServer` process sharing the global
/// reconnect semaphore. Reads one URL per line from `--config` (never passed via argv).
pub fn run_relay_multi(args: &[String]) {
    let mut config_path = String::new();
    let mut port: u16 = 8555;

    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--config" | "-c" => {
                if i + 1 < args.len() {
                    config_path = args[i + 1].clone();
                    i += 1;
                }
            }
            "--port" | "-p" => {
                if i + 1 < args.len() {
                    port = args[i + 1].parse().unwrap_or(8555);
                    i += 1;
                }
            }
            _ => {}
        }
        i += 1;
    }

    if config_path.is_empty() {
        eprintln!("Usage: hydra-engine relay-multi --config <streams.txt> [--port 8555]");
        std::process::exit(1);
    }

    let content = match std::fs::read_to_string(&config_path) {
        Ok(c) => c,
        Err(e) => {
            eprintln!("❌ Failed to read config file '{}': {}", config_path, e);
            std::process::exit(1);
        }
    };

    let urls: Vec<String> = content
        .lines()
        .map(str::trim)
        .filter(|l| !l.is_empty() && !l.starts_with('#'))
        .map(ToString::to_string)
        .collect();

    if urls.is_empty() {
        eprintln!("❌ No active streams found in '{}'", config_path);
        std::process::exit(1);
    }

    let rt = tokio::runtime::Builder::new_multi_thread()
        .enable_all()
        .build()
        .expect("Failed to build Tokio runtime for multi-stream RTSP Relay");

    rt.block_on(async move {
        let addr = format!("0.0.0.0:{}", port).parse().expect("Invalid RTSP port");
        let manager = crate::rtsp::RtspRelayManager::new();
        let server = crate::rtsp::RtspServer::new(addr, manager.clone());

        println!("🚀 [HydraStream Multi-Relay] Starting {} streams on rtsp://0.0.0.0:{}/s1..s{}", urls.len(), port, urls.len());
        for (idx, url) in urls.into_iter().enumerate() {
            let sid = format!("s{}", idx + 1);
            let mgr = manager.clone();
            let (sdp_tx, sdp_rx) = tokio::sync::oneshot::channel();
            let (pkt_tx, _) = tokio::sync::broadcast::channel(512);
            let ingest_tx = pkt_tx.clone();
            let sid_log = sid.clone();

            tokio::spawn(async move {
                if let Err(e) = crate::rtsp::run_relay_ingest(url, ingest_tx, sdp_tx).await {
                    eprintln!("❌ [Multi-Relay {}] Ingest error: {}", sid_log, e);
                }
            });

            tokio::spawn(async move {
                if let Ok(sdp) = sdp_rx.await {
                    let tx = mgr.register(sid.clone(), sdp);
                    let mut fwd_rx = pkt_tx.subscribe();
                    println!("✅ [Multi-Relay] Stream ready at rtsp://0.0.0.0:{}/{}", port, sid);
                    while let Ok(pkt) = fwd_rx.recv().await {
                        let _ = tx.send(pkt);
                    }
                }
            });
        }

        if let Err(e) = server.run().await {
            eprintln!("❌ [RTSP Server Error] {}", e);
        }
    });
}
