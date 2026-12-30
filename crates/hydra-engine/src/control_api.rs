//! Local Control Plane API over Unix Domain Socket (0600, dir 0700) with SO_PEERCRED verification.
//! - Safe stale-socket removal: probes existing socket first and refuses to unlink if live.
//! - Strict message size cap (64 KB) and read/write timeouts.
//! - Ephemeral credentials arrive ONLY in the JSON body of POST /internal/v1/sessions and are
//!   never logged, echoed, or exposed by metrics endpoints.

use std::collections::HashMap;
#[cfg(unix)]
use std::path::Path;
use std::path::PathBuf;
use std::sync::Arc;
use std::time::Duration;

use parking_lot::RwLock;
use serde::{Deserialize, Serialize};
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt};
#[cfg(unix)]
use tokio::net::{UnixListener, UnixStream};
#[cfg(windows)]
use tokio::net::TcpListener;

#[path = "control_api_auth.rs"]
mod auth;
#[path = "control_api_routes.rs"]
mod routes;

use crate::codecs::mock_decoder::MockDecoder;
use crate::frame::{FramePipelineKey, HydraFrameManager};
use crate::media::MediaSession;
use crate::rtsp::ingest_metrics::{IngestMetrics, IngestMetricsSnapshot};

pub const MAX_CONTROL_BODY_BYTES: usize = 64 * 1024;
const MAX_HTTP_HEADER_BYTES: usize = 8 * 1024;

#[derive(Debug, Deserialize)]
pub struct StartSessionRequest {
    pub source_id: String,
    #[serde(default)]
    pub tenant_id: String,
    #[serde(default)]
    pub kind: String,
    #[serde(default)]
    pub codec: String,
    #[serde(default)]
    pub host_ip: String,
    #[serde(default)]
    pub port: u16,
    #[serde(default)]
    pub path: String,
    #[serde(default)]
    pub username: String,
    #[serde(default)]
    pub secret: String,
}

#[derive(Debug, Deserialize)]
pub struct RegisterConsumerRequest {
    pub consumer_id: String,
    pub representation: String, // "compressed" | "decoded"
    #[serde(default)]
    pub pixel_format: String,
    #[serde(default)]
    pub width: u32,
    #[serde(default)]
    pub height: u32,
    #[serde(default)]
    pub target_fps: f64,
}

#[derive(Debug, Serialize)]
pub struct ConsumerHandleResponse {
    pub consumer_id: String,
    pub source_id: String,
    pub representation: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub shm_key: Option<String>,
}

#[derive(Debug, Serialize)]
pub struct SessionMetricsResponse {
    pub source_id: String,
    pub stream_epoch: u64,
    pub reconnect_count: u64,
    pub published_packets: u64,
    pub dropped_packets_total: u64,
    pub ingest_fps: f64,
    pub decoder_active: bool,
    pub compressed_consumers: usize,
    pub decoded_consumers: usize,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub rtsp_ingest: Option<IngestMetricsSnapshot>,
}

struct ManagedSession {
    media: Arc<MediaSession>,
    ingest_metrics: Arc<IngestMetrics>,
    compressed_consumers: Vec<String>,
    decoded_keys: HashMap<String, FramePipelineKey>,
}

pub struct ControlState {
    sessions: RwLock<HashMap<String, ManagedSession>>,
    frame_mgr: Arc<HydraFrameManager>,
}

impl Default for ControlState {
    fn default() -> Self {
        Self::new()
    }
}

impl ControlState {
    pub fn new() -> Self {
        let frame_mgr = Arc::new(HydraFrameManager::new(
            Duration::from_secs(5),
            Arc::new(|| Box::new(MockDecoder::new())),
        ));
        Self {
            sessions: RwLock::new(HashMap::new()),
            frame_mgr,
        }
    }

    pub fn with_frame_manager(frame_mgr: Arc<HydraFrameManager>) -> Self {
        Self {
            sessions: RwLock::new(HashMap::new()),
            frame_mgr,
        }
    }

    pub fn session_count(&self) -> usize {
        self.sessions.read().len()
    }
}

/// Prepares the socket directory (0700), safely unlinks only stale sockets, binds, and chmods 0600.
#[cfg(unix)]
pub fn bind_secure_uds(sock_path: &Path) -> Result<UnixListener, String> {
    use std::os::unix::fs::PermissionsExt;

    if let Some(parent) = sock_path.parent() {
        if !parent.as_os_str().is_empty() {
            std::fs::create_dir_all(parent).map_err(|e| format!("mkdir socket dir: {}", e))?;
            std::fs::set_permissions(parent, std::fs::Permissions::from_mode(0o700))
                .map_err(|e| format!("chmod socket dir: {}", e))?;
        }
    }

    if sock_path.exists() {
        // Probe liveness: never unlink a socket held by an active process.
        if std::os::unix::net::UnixStream::connect(sock_path).is_ok() {
            return Err(format!("control socket {:?} is already active", sock_path));
        }
        std::fs::remove_file(sock_path).map_err(|e| format!("remove stale socket: {}", e))?;
    }

    let listener = UnixListener::bind(sock_path).map_err(|e| format!("bind uds failed: {}", e))?;
    std::fs::set_permissions(sock_path, std::fs::Permissions::from_mode(0o600))
        .map_err(|e| format!("chmod socket 0600: {}", e))?;
    Ok(listener)
}

#[cfg(target_os = "linux")]
fn verify_peer_uid(stream: &UnixStream) -> Result<(), String> {
    let cred = stream.peer_cred().map_err(|e| format!("SO_PEERCRED failed: {}", e))?;
    let my_uid = unsafe { libc::geteuid() };
    if cred.uid() != my_uid {
        return Err(format!("unauthorized peer uid {} (expected {})", cred.uid(), my_uid));
    }
    Ok(())
}

#[cfg(all(unix, not(target_os = "linux")))]
fn verify_peer_uid(_stream: &UnixStream) -> Result<(), String> {
    Ok(())
}

pub struct ControlApiServer {
    sock_path: PathBuf,
    state: Arc<ControlState>,
}

impl ControlApiServer {
    pub fn new(sock_path: PathBuf, state: Arc<ControlState>) -> Self {
        Self { sock_path, state }
    }

    #[cfg(unix)]
    pub async fn run(&self) -> Result<(), String> {
        let listener = bind_secure_uds(&self.sock_path)?;
        loop {
            match listener.accept().await {
                Ok((stream, _)) => {
                    let st = Arc::clone(&self.state);
                    tokio::spawn(async move {
                        let _ = handle_uds_client(stream, st).await;
                    });
                }
                Err(_) => break,
            }
        }
        let _ = std::fs::remove_file(&self.sock_path);
        Ok(())
    }

    #[cfg(windows)]
    pub async fn run(&self) -> Result<(), String> {
        let port: u16 = std::env::var("HYDRA_CONTROL_PORT")
            .ok()
            .and_then(|v| v.parse().ok())
            .unwrap_or(0);
        let listener = TcpListener::bind(("127.0.0.1", port))
            .await
            .map_err(|e| format!("bind control tcp failed: {}", e))?;
        let local_addr = listener
            .local_addr()
            .map_err(|e| format!("control local_addr failed: {}", e))?;
        let token: Arc<str> = Arc::from(auth::resolve_control_token()?);
        if let Some(parent) = self.sock_path.parent() {
            if !parent.as_os_str().is_empty() {
                let _ = std::fs::create_dir_all(parent);
            }
        }
        let meta = serde_json::json!({
            "addr": local_addr.to_string(),
            "token": token.as_ref(),
        });
        std::fs::write(&self.sock_path, meta.to_string())
            .map_err(|e| format!("write control endpoint file failed: {}", e))?;
        loop {
            match listener.accept().await {
                Ok((mut stream, _)) => {
                    let st = Arc::clone(&self.state);
                    let tok = Arc::clone(&token);
                    tokio::spawn(async move {
                        let _ = handle_control_stream(&mut stream, st, Some(tok)).await;
                    });
                }
                Err(_) => break,
            }
        }
        let _ = std::fs::remove_file(&self.sock_path);
        Ok(())
    }
}

#[cfg(unix)]
async fn handle_uds_client(mut stream: UnixStream, state: Arc<ControlState>) -> Result<(), String> {
    verify_peer_uid(&stream)?;
    handle_control_stream(&mut stream, state, None).await
}

async fn handle_control_stream<S: AsyncRead + AsyncWrite + Unpin>(
    stream: &mut S,
    state: Arc<ControlState>,
    expected_token: Option<Arc<str>>,
) -> Result<(), String> {
    let (method, path, token, body) =
        tokio::time::timeout(Duration::from_secs(5), read_http_request(stream))
            .await
            .map_err(|_| "request timeout".to_string())??;

    let (status, resp_json) = match expected_token {
        Some(ref expected)
            if !token
                .as_deref()
                .map(|got| auth::constant_time_eq(got, expected))
                .unwrap_or(false) =>
        {
            (401, r#"{"error":"unauthorized"}"#.to_string())
        }
        _ => routes::dispatch_request_async(&state, &method, &path, &body).await,
    };
    let reason = match status {
        200 => "OK",
        201 => "Created",
        204 => "No Content",
        400 => "Bad Request",
        401 => "Unauthorized",
        404 => "Not Found",
        409 => "Conflict",
        413 => "Payload Too Large",
        502 => "Bad Gateway",
        504 => "Gateway Timeout",
        _ => "Internal Server Error",
    };
    let resp = format!(
        "HTTP/1.1 {} {}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
        status,
        reason,
        resp_json.len(),
        resp_json
    );
    let _ = tokio::time::timeout(Duration::from_secs(5), stream.write_all(resp.as_bytes())).await;
    Ok(())
}

async fn read_http_request<S: AsyncRead + Unpin>(
    stream: &mut S,
) -> Result<(String, String, Option<String>, Vec<u8>), String> {
    let mut buf = Vec::with_capacity(1024);
    let mut tmp = [0u8; 1024];
    let header_end = loop {
        let n = stream.read(&mut tmp).await.map_err(|e| e.to_string())?;
        if n == 0 {
            return Err("unexpected EOF".into());
        }
        buf.extend_from_slice(&tmp[..n]);
        if let Some(pos) = buf.windows(4).position(|w| w == b"\r\n\r\n") {
            break pos + 4;
        }
        if buf.len() > MAX_HTTP_HEADER_BYTES {
            return Err("header too large".into());
        }
    };

    let head = String::from_utf8_lossy(&buf[..header_end]);
    let mut lines = head.lines();
    let req_line = lines.next().ok_or("missing request line")?;
    let mut parts = req_line.split_whitespace();
    let method = parts.next().ok_or("missing method")?.to_uppercase();
    let path = parts.next().ok_or("missing path")?.split('?').next().unwrap_or("/").to_string();

    let mut content_len: usize = 0;
    let mut token: Option<String> = None;
    for l in lines {
        if let Some((k, v)) = l.split_once(':') {
            let key = k.trim();
            if key.eq_ignore_ascii_case("content-length") {
                content_len = v.trim().parse().map_err(|_| "invalid content-length")?;
            } else if key.eq_ignore_ascii_case("x-hydra-control-token") {
                token = Some(v.trim().to_string());
            }
        }
    }
    if content_len > MAX_CONTROL_BODY_BYTES {
        return Err("body too large".into());
    }

    let mut body = buf[header_end..].to_vec();
    while body.len() < content_len {
        let n = stream.read(&mut tmp).await.map_err(|e| e.to_string())?;
        if n == 0 {
            break;
        }
        body.extend_from_slice(&tmp[..n]);
    }
    body.truncate(content_len);
    Ok((method, path, token, body))
}
