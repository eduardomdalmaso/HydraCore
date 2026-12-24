//! Local Control Plane API over Unix Domain Socket (0600, dir 0700) with SO_PEERCRED verification.
//! - Safe stale-socket removal: probes existing socket first and refuses to unlink if live.
//! - Strict message size cap (64 KB) and read/write timeouts.
//! - Ephemeral credentials arrive ONLY in the JSON body of POST /internal/v1/sessions and are
//!   never logged, echoed, or exposed by metrics endpoints.

use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::Duration;

use parking_lot::RwLock;
use serde::{Deserialize, Serialize};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::{UnixListener, UnixStream};

use crate::codecs::mock_decoder::MockDecoder;
use crate::frame::{FramePipelineKey, HydraFrameManager};
use crate::media::{CodecKind, MediaSession, PixelFormat};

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
}

struct ManagedSession {
    media: Arc<MediaSession>,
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

#[cfg(not(target_os = "linux"))]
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
}

async fn handle_uds_client(mut stream: UnixStream, state: Arc<ControlState>) -> Result<(), String> {
    verify_peer_uid(&stream)?;
    let (method, path, body) = tokio::time::timeout(Duration::from_secs(5), read_http_request(&mut stream))
        .await
        .map_err(|_| "request timeout".to_string())??;

    let (status, resp_json) = dispatch_request(&state, &method, &path, &body);
    let reason = match status {
        200 => "OK",
        201 => "Created",
        204 => "No Content",
        400 => "Bad Request",
        404 => "Not Found",
        409 => "Conflict",
        413 => "Payload Too Large",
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

async fn read_http_request(stream: &mut UnixStream) -> Result<(String, String, Vec<u8>), String> {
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
    for l in lines {
        if let Some((k, v)) = l.split_once(':') {
            if k.trim().eq_ignore_ascii_case("content-length") {
                content_len = v.trim().parse().map_err(|_| "invalid content-length")?;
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
    Ok((method, path, body))
}

fn dispatch_request(state: &ControlState, method: &str, path: &str, body: &[u8]) -> (u16, String) {
    let trimmed = path.trim_end_matches('/');
    if method == "POST" && trimmed == "/internal/v1/sessions" {
        let req: StartSessionRequest = match serde_json::from_slice(body) {
            Ok(r) => r,
            Err(_) => return (400, r#"{"error":"invalid JSON"}"#.into()),
        };
        if req.source_id.trim().is_empty() {
            return (400, r#"{"error":"source_id is required"}"#.into());
        }
        // Ephemeral username/secret are dropped at end of scope and never logged or persisted.
        let _ephemeral_cred = (req.username, req.secret);
        let codec = if req.codec.eq_ignore_ascii_case("h265") || req.codec.eq_ignore_ascii_case("hevc") {
            CodecKind::H265
        } else {
            CodecKind::H264
        };
        let media = match MediaSession::new(req.source_id.clone(), codec) {
            Ok(m) => m,
            Err(e) => return (400, format!(r#"{{"error":"{}"}}"#, e)),
        };
        let mut map = state.sessions.write();
        if map.contains_key(&req.source_id) {
            return (409, r#"{"error":"session already exists"}"#.into());
        }
        map.insert(
            req.source_id,
            ManagedSession {
                media,
                compressed_consumers: Vec::new(),
                decoded_keys: HashMap::new(),
            },
        );
        return (201, r#"{"status":"started"}"#.into());
    }

    let rest = match trimmed.strip_prefix("/internal/v1/sessions/") {
        Some(r) => r,
        None => return (404, r#"{"error":"not found"}"#.into()),
    };
    let segs: Vec<&str> = rest.split('/').collect();
    let source_id = segs[0];

    if segs.len() == 1 && method == "DELETE" {
        let removed = state.sessions.write().remove(source_id);
        return match removed {
            Some(s) => {
                for (cid, key) in s.decoded_keys {
                    if let Some(tok) = state.frame_mgr.unregister_consumer(&key, &cid) {
                        let _ = state.frame_mgr.try_expire_idle(&key, tok);
                    }
                }
                (204, String::new())
            }
            None => (404, r#"{"error":"session not found"}"#.into()),
        };
    }

    if segs.len() == 2 && segs[1] == "metrics" && method == "GET" {
        let map = state.sessions.read();
        let s = match map.get(source_id) {
            Some(s) => s,
            None => return (404, r#"{"error":"session not found"}"#.into()),
        };
        let snap = s.media.snapshot();
        let out = SessionMetricsResponse {
            source_id: snap.source_id,
            stream_epoch: snap.hub.stream_epoch,
            reconnect_count: snap.hub.reconnect_count,
            published_packets: snap.hub.published_packets,
            dropped_packets_total: snap.hub.total_dropped_packets,
            ingest_fps: 0.0,
            decoder_active: !s.decoded_keys.is_empty(),
            compressed_consumers: s.compressed_consumers.len(),
            decoded_consumers: s.decoded_keys.len(),
        };
        return (200, serde_json::to_string(&out).unwrap_or_default());
    }

    if segs.len() == 2 && segs[1] == "consumers" && method == "POST" {
        let req: RegisterConsumerRequest = match serde_json::from_slice(body) {
            Ok(r) => r,
            Err(_) => return (400, r#"{"error":"invalid JSON"}"#.into()),
        };
        let mut map = state.sessions.write();
        let s = match map.get_mut(source_id) {
            Some(s) => s,
            None => return (404, r#"{"error":"session not found"}"#.into()),
        };
        if req.representation.eq_ignore_ascii_case("decoded") {
            let fmt = match req.pixel_format.to_lowercase().as_str() {
                "rgb24" => PixelFormat::Rgb24,
                "bgr24" => PixelFormat::Bgr24,
                _ => PixelFormat::Nv12,
            };
            let w = if req.width > 0 { req.width } else { 640 };
            let h = if req.height > 0 { req.height } else { 360 };
            match state.frame_mgr.register_consumer(source_id, s.media.snapshot().codec, fmt, w, h, vec![], &req.consumer_id) {
                Ok(handle) => {
                    s.decoded_keys.insert(req.consumer_id.clone(), handle.key);
                    s.media.set_decoder_active(true);
                    let resp = ConsumerHandleResponse {
                        consumer_id: req.consumer_id,
                        source_id: source_id.to_string(),
                        representation: "decoded".into(),
                        shm_key: Some(handle.shm_key),
                    };
                    return (201, serde_json::to_string(&resp).unwrap_or_default());
                }
                Err(e) => return (400, format!(r#"{{"error":"{}"}}"#, e)),
            }
        }
        s.compressed_consumers.push(req.consumer_id.clone());
        let resp = ConsumerHandleResponse {
            consumer_id: req.consumer_id,
            source_id: source_id.to_string(),
            representation: "compressed".into(),
            shm_key: None,
        };
        return (201, serde_json::to_string(&resp).unwrap_or_default());
    }

    if segs.len() == 3 && segs[1] == "consumers" && method == "DELETE" {
        let cid = segs[2];
        let mut map = state.sessions.write();
        let s = match map.get_mut(source_id) {
            Some(s) => s,
            None => return (404, r#"{"error":"session not found"}"#.into()),
        };
        s.compressed_consumers.retain(|c| c != cid);
        if let Some(key) = s.decoded_keys.remove(cid) {
            let _ = state.frame_mgr.unregister_consumer(&key, cid);
            if s.decoded_keys.is_empty() {
                s.media.set_decoder_active(false);
            }
        }
        return (204, String::new());
    }

    (404, r#"{"error":"not found"}"#.into())
}
