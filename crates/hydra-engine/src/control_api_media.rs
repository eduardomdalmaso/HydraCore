//! Async media utility endpoints (probe, snapshot) for the local Control Plane API.

use std::time::Duration;

use serde::Deserialize;

#[derive(Debug, Deserialize)]
struct ProbeRequest {
    url: String,
    #[serde(default = "default_probe_timeout_ms")]
    timeout_ms: u64,
}

fn default_probe_timeout_ms() -> u64 {
    2500
}

#[derive(Debug, Deserialize)]
struct SnapshotRequest {
    url: String,
    #[serde(default = "default_snapshot_timeout_secs")]
    timeout_secs: u64,
}

fn default_snapshot_timeout_secs() -> u64 {
    4
}

pub(super) async fn handle_probe(body: &[u8]) -> (u16, String) {
    let req: ProbeRequest = match serde_json::from_slice(body) {
        Ok(r) => r,
        Err(_) => return (400, r#"{"error":"invalid JSON"}"#.into()),
    };
    if req.url.trim().is_empty() {
        return (400, r#"{"error":"url is required"}"#.into());
    }
    let timeout = Duration::from_millis(req.timeout_ms.clamp(250, 30_000));
    match tokio::time::timeout(timeout, crate::rtsp::probe::probe_url(&req.url)).await {
        Ok(Ok(res)) => (200, serde_json::to_string(&res).unwrap_or_default()),
        Ok(Err(e)) => (
            502,
            serde_json::json!({ "error": format!("probe failed: {}", e) }).to_string(),
        ),
        Err(_) => (504, r#"{"error":"probe timeout"}"#.into()),
    }
}

pub(super) async fn handle_snapshot(body: &[u8]) -> (u16, String) {
    let req: SnapshotRequest = match serde_json::from_slice(body) {
        Ok(r) => r,
        Err(_) => return (400, r#"{"error":"invalid JSON"}"#.into()),
    };
    if req.url.trim().is_empty() {
        return (400, r#"{"error":"url is required"}"#.into());
    }
    let secs = req.timeout_secs.clamp(1, 30);
    match crate::rtsp::snapshot::capture_snapshot_native(&req.url, secs).await {
        Ok(bytes) => (
            200,
            serde_json::json!({ "jpeg_b64": base64_encode(&bytes) }).to_string(),
        ),
        Err(e) => (
            502,
            serde_json::json!({ "error": format!("snapshot failed: {}", e) }).to_string(),
        ),
    }
}

pub(super) fn base64_encode(input: &[u8]) -> String {
    const TABLE: &[u8; 64] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
    let mut out = String::with_capacity(((input.len() + 2) / 3) * 4);
    for chunk in input.chunks(3) {
        let b0 = chunk[0] as u32;
        let b1 = if chunk.len() > 1 { chunk[1] as u32 } else { 0 };
        let b2 = if chunk.len() > 2 { chunk[2] as u32 } else { 0 };
        let n = (b0 << 16) | (b1 << 8) | b2;
        out.push(TABLE[((n >> 18) & 0x3f) as usize] as char);
        out.push(TABLE[((n >> 12) & 0x3f) as usize] as char);
        out.push(if chunk.len() > 1 {
            TABLE[((n >> 6) & 0x3f) as usize] as char
        } else {
            '='
        });
        out.push(if chunk.len() > 2 {
            TABLE[(n & 0x3f) as usize] as char
        } else {
            '='
        });
    }
    out
}
