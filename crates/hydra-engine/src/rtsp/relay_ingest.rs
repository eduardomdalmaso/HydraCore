//! Ingestão RTSP com Digest Auth (DESCRIBE/SETUP/PLAY), reconexão automática anti-flood
//! (backoff exponencial + jitter, semáforo global), timeout de leitura e watchdog de baixa vazão.

use std::error::Error;
use std::time::{Duration, Instant};

use bytes::Bytes;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpStream;
use tokio::sync::{broadcast, oneshot};
use url::Url;

use crate::reconnect::{
    global_reconnect_semaphore, LowBitrateWatchdog, ReconnectPolicy,
    CONNECT_HANDSHAKE_TIMEOUT, DEGRADED_WINDOW, MIN_HEALTHY_BYTES_PER_SEC, READ_TIMEOUT,
};

/// Configurable timeouts and watchdog thresholds for RTSP ingest (production defaults in `Default`).
#[derive(Debug, Clone, Copy)]
pub struct RelayIngestConfig {
    pub read_timeout: Duration,
    pub handshake_timeout: Duration,
    pub min_healthy_bytes_per_sec: u64,
    pub degraded_window: Duration,
}

impl Default for RelayIngestConfig {
    fn default() -> Self {
        Self {
            read_timeout: READ_TIMEOUT,
            handshake_timeout: CONNECT_HANDSHAKE_TIMEOUT,
            min_healthy_bytes_per_sec: MIN_HEALTHY_BYTES_PER_SEC,
            degraded_window: DEGRADED_WINDOW,
        }
    }
}

pub(super) fn percent_decode(s: &str) -> String {
    let bytes = s.as_bytes();
    let mut out = Vec::with_capacity(bytes.len());
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'%' && i + 2 < bytes.len() {
            if let (Some(hi), Some(lo)) = (hex_val(bytes[i + 1]), hex_val(bytes[i + 2])) {
                out.push((hi << 4) | lo);
                i += 3;
                continue;
            }
        }
        out.push(bytes[i]);
        i += 1;
    }
    String::from_utf8_lossy(&out).into_owned()
}

fn hex_val(b: u8) -> Option<u8> {
    match b {
        b'0'..=b'9' => Some(b - b'0'),
        b'a'..=b'f' => Some(b - b'a' + 10),
        b'A'..=b'F' => Some(b - b'A' + 10),
        _ => None,
    }
}

fn build_digest_header(
    username: &str,
    password: &str,
    realm: &str,
    nonce: &str,
    method: &str,
    uri: &str,
) -> String {
    let ha1 = format!("{:x}", md5::compute(format!("{}:{}:{}", username, realm, password)));
    let ha2 = format!("{:x}", md5::compute(format!("{}:{}", method, uri)));
    let resp_hash = format!("{:x}", md5::compute(format!("{}:{}:{}", ha1, nonce, ha2)));
    format!(
        "Digest username=\"{}\", realm=\"{}\", nonce=\"{}\", uri=\"{}\", response=\"{}\"",
        username, realm, nonce, uri, resp_hash
    )
}

pub async fn run_relay_ingest(
    source_url: String,
    tx: broadcast::Sender<Bytes>,
    sdp_out: oneshot::Sender<String>,
) -> Result<(), Box<dyn Error + Send + Sync>> {
    run_relay_ingest_with_config(source_url, tx, sdp_out, RelayIngestConfig::default()).await
}

pub async fn run_relay_ingest_with_config(
    source_url: String,
    tx: broadcast::Sender<Bytes>,
    sdp_out: oneshot::Sender<String>,
    cfg: RelayIngestConfig,
) -> Result<(), Box<dyn Error + Send + Sync>> {
    let parsed = Url::parse(&source_url)?;
    let host = parsed.host_str().ok_or("Missing host")?.to_string();
    let port = parsed.port().unwrap_or(554);
    let username = percent_decode(parsed.username());
    let password = percent_decode(parsed.password().unwrap_or(""));
    let target_addr = format!("{}:{}", host, port);
    let uri = match parsed.query() {
        Some(q) if !q.is_empty() => format!("rtsp://{}:{}{}?{}", host, port, parsed.path(), q),
        _ => format!("rtsp://{}:{}{}", host, port, parsed.path()),
    };
    let base_uri = format!("rtsp://{}:{}{}", host, port, parsed.path());

    let mut policy = ReconnectPolicy::new();
    let mut sdp_tx = Some(sdp_out);

    loop {
        let started = Instant::now();
        let res = run_single_session(&target_addr, &uri, &base_uri, &username, &password, &tx, &mut sdp_tx, &cfg).await;
        let streamed_for = started.elapsed();

        match res {
            Ok(reason) => {
                eprintln!("⚠️ [Relay Ingest] {} ended: {}", target_addr, reason);
            }
            Err(e) => {
                eprintln!("⚠️ [Relay Ingest] {} error: {}", target_addr, e);
            }
        }

        policy.record_stream_ended(streamed_for);
        let delay: Duration = policy.next_delay();
        eprintln!(
            "🔄 [Relay Ingest] {} reconnecting in {}ms (attempt #{})",
            target_addr,
            delay.as_millis(),
            policy.attempt()
        );
        tokio::time::sleep(delay).await;
    }
}

async fn connect_and_negotiate(
    target_addr: &str,
    uri: &str,
    base_uri: &str,
    username: &str,
    password: &str,
) -> Result<(TcpStream, String, Vec<u8>), Box<dyn Error + Send + Sync>> {
    let mut stream = TcpStream::connect(target_addr).await?;
    let mut buf = vec![0u8; 8192];

    // 1. DESCRIBE (with Digest challenge if required)
    let req1 = format!(
        "DESCRIBE {} RTSP/1.0\r\nCSeq: 1\r\nAccept: application/sdp\r\nUser-Agent: HydraStream\r\n\r\n",
        uri
    );
    stream.write_all(req1.as_bytes()).await?;
    let n = stream.read(&mut buf).await?;
    let resp1 = String::from_utf8_lossy(&buf[..n]).into_owned();

    let mut realm = String::new();
    let mut nonce = String::new();
    let resp_describe = if resp1.contains("401 Unauthorized") {
        realm = extract_param(&resp1, "realm=\"", "\"");
        nonce = extract_param(&resp1, "nonce=\"", "\"");
        let auth_hdr = build_digest_header(username, password, &realm, &nonce, "DESCRIBE", uri);
        let req2 = format!(
            "DESCRIBE {} RTSP/1.0\r\nCSeq: 2\r\nAccept: application/sdp\r\nUser-Agent: HydraStream\r\nAuthorization: {}\r\n\r\n",
            uri, auth_hdr
        );
        stream.write_all(req2.as_bytes()).await?;
        let n = stream.read(&mut buf).await?;
        String::from_utf8_lossy(&buf[..n]).into_owned()
    } else {
        resp1
    };

    if !resp_describe.starts_with("RTSP/1.0 200") {
        let status = resp_describe.lines().next().unwrap_or("unknown");
        return Err(format!("Upstream DESCRIBE failed: {}", status).into());
    }

    let sdp = resp_describe
        .find("\r\n\r\n")
        .map(|pos| resp_describe[pos + 4..].to_string())
        .unwrap_or_default();

    // 2. SETUP video track
    let mut track_uri = format!("{}/trackID=video", base_uri.trim_end_matches('/'));
    let mut in_video = false;
    for line in sdp.lines() {
        let trimmed = line.trim();
        if trimmed.starts_with("m=") {
            in_video = trimmed.starts_with("m=video");
            continue;
        }
        if in_video && trimmed.starts_with("a=control:") {
            let ctrl = trimmed["a=control:".len()..].trim();
            if ctrl != "*" && !ctrl.is_empty() {
                track_uri = if ctrl.starts_with("rtsp://") {
                    ctrl.to_string()
                } else {
                    format!("{}/{}", base_uri.trim_end_matches('/'), ctrl.trim_start_matches('/'))
                };
                break;
            }
        }
    }

    let setup_auth = if !realm.is_empty() && !nonce.is_empty() {
        format!(
            "Authorization: {}\r\n",
            build_digest_header(username, password, &realm, &nonce, "SETUP", &track_uri)
        )
    } else {
        String::new()
    };
    let req_setup = format!(
        "SETUP {} RTSP/1.0\r\nCSeq: 3\r\nUser-Agent: HydraStream\r\n{}Transport: RTP/AVP/TCP;unicast;interleaved=0-1\r\n\r\n",
        track_uri, setup_auth
    );
    stream.write_all(req_setup.as_bytes()).await?;
    let n = stream.read(&mut buf).await?;
    let resp3 = String::from_utf8_lossy(&buf[..n]).into_owned();
    if !resp3.starts_with("RTSP/1.0 200") {
        let status = resp3.lines().next().unwrap_or("unknown");
        return Err(format!("Upstream SETUP failed: {}", status).into());
    }
    let session = extract_session(&resp3);

    // 3. PLAY
    let play_auth = if !realm.is_empty() && !nonce.is_empty() {
        format!(
            "Authorization: {}\r\n",
            build_digest_header(username, password, &realm, &nonce, "PLAY", uri)
        )
    } else {
        String::new()
    };
    let req_play = format!(
        "PLAY {} RTSP/1.0\r\nCSeq: 4\r\nUser-Agent: HydraStream\r\n{}Session: {}\r\nRange: npt=0.000-\r\n\r\n",
        uri, play_auth, session
    );
    stream.write_all(req_play.as_bytes()).await?;
    let n = stream.read(&mut buf).await?;
    let resp4 = String::from_utf8_lossy(&buf[..n]).into_owned();
    if !resp4.starts_with("RTSP/1.0 200") {
        let status = resp4.lines().next().unwrap_or("unknown");
        return Err(format!("Upstream PLAY failed: {}", status).into());
    }

    let residual = resp4
        .find("\r\n\r\n")
        .map(|pos| {
            let tail_start = pos + 4;
            if tail_start < n {
                buf[tail_start..n].to_vec()
            } else {
                Vec::new()
            }
        })
        .unwrap_or_default();

    Ok((stream, sdp, residual))
}

async fn run_single_session(
    target_addr: &str,
    uri: &str,
    base_uri: &str,
    username: &str,
    password: &str,
    tx: &broadcast::Sender<Bytes>,
    sdp_tx: &mut Option<oneshot::Sender<String>>,
    cfg: &RelayIngestConfig,
) -> Result<&'static str, Box<dyn Error + Send + Sync>> {
    // Limit concurrent handshakes globally; release permit before RTP streaming loop.
    let (mut stream, sdp, residual) = {
        let _permit = global_reconnect_semaphore().acquire().await?;
        println!("🔄 [Relay Ingest] Connecting to source at {}", target_addr);
        tokio::time::timeout(
            cfg.handshake_timeout,
            connect_and_negotiate(target_addr, uri, base_uri, username, password),
        )
        .await
        .map_err(|_| "connect/handshake timeout")??
    };

    if let Some(sender) = sdp_tx.take() {
        let _ = sender.send(sdp);
    }
    println!("✅ [Relay Ingest] Video stream negotiated successfully. Forwarding RTP packets...");

    if !residual.is_empty() {
        let _ = tx.send(Bytes::from(residual));
    }

    let mut watchdog = LowBitrateWatchdog::new(
        cfg.min_healthy_bytes_per_sec,
        cfg.degraded_window,
        Instant::now(),
    );
    let mut rtp_buf = vec![0u8; 65536];
    loop {
        let read_res = tokio::time::timeout(cfg.read_timeout, stream.read(&mut rtp_buf)).await;
        let n = match read_res {
            Ok(Ok(0)) => return Ok("EOF"),
            Ok(Ok(n)) => n,
            Ok(Err(e)) => return Err(e.into()),
            Err(_) => return Ok("read timeout (stale stream)"),
        };

        let _ = tx.send(Bytes::copy_from_slice(&rtp_buf[..n]));
        if watchdog.record_bytes(n, Instant::now()) {
            return Ok("degraded bitrate (<min for window)");
        }
    }
}

fn extract_param(text: &str, start_tag: &str, end_tag: &str) -> String {
    if let Some(start) = text.find(start_tag) {
        let s = &text[start + start_tag.len()..];
        if let Some(end) = s.find(end_tag) {
            return s[..end].to_string();
        }
    }
    "".to_string()
}

fn extract_session(resp: &str) -> String {
    for line in resp.lines() {
        if line.to_ascii_lowercase().starts_with("session:") {
            let val = line["session:".len()..].trim();
            if let Some(sc) = val.find(';') {
                return val[..sc].trim().to_string();
            }
            return val.to_string();
        }
    }
    "1".to_string()
}
