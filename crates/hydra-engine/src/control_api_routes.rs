//! HTTP route dispatch handlers for the local Control Plane API.

use std::collections::HashMap;
use std::sync::Arc;

#[path = "control_api_media.rs"]
mod media_routes;

use super::{
    ConsumerHandleResponse, ControlState, ManagedSession, RegisterConsumerRequest,
    SessionMetricsResponse, StartSessionRequest,
};
use crate::media::{CodecKind, MediaSession, PixelFormat};
use crate::rtsp::ingest_metrics::IngestMetrics;

pub(super) async fn dispatch_request_async(
    state: &ControlState,
    method: &str,
    path: &str,
    body: &[u8],
) -> (u16, String) {
    let trimmed = path.trim_end_matches('/');
    if method == "POST" && trimmed == "/internal/v1/probe" {
        return media_routes::handle_probe(body).await;
    }
    if method == "POST" && trimmed == "/internal/v1/snapshot" {
        return media_routes::handle_snapshot(body).await;
    }
    dispatch_request(state, method, path, body)
}

impl ControlState {
    /// Returns the shared RTSP IngestMetrics collector for a session, allowing ingestors
    /// to update counters that are served live over HTTP.
    pub fn ingest_metrics(&self, source_id: &str) -> Option<Arc<IngestMetrics>> {
        self.sessions
            .read()
            .get(source_id)
            .map(|s| Arc::clone(&s.ingest_metrics))
    }
}

pub(super) fn dispatch_request(
    state: &ControlState,
    method: &str,
    path: &str,
    body: &[u8],
) -> (u16, String) {
    let trimmed = path.trim_end_matches('/');
    if method == "GET" && trimmed == "/internal/v1/health" {
        return (
            200,
            serde_json::json!({
                "status": "ok",
                "engine": "hydra-engine",
                "sessions": state.session_count(),
            })
            .to_string(),
        );
    }
    if method == "GET" && trimmed == "/internal/v1/sessions" {
        return handle_list_sessions(state);
    }
    if method == "POST" && trimmed == "/internal/v1/sessions" {
        return handle_start_session(state, body);
    }

    let rest = match trimmed.strip_prefix("/internal/v1/sessions/") {
        Some(r) => r,
        None => return (404, r#"{"error":"not found"}"#.into()),
    };
    let segs: Vec<&str> = rest.split('/').collect();
    let source_id = segs[0];

    if segs.len() == 1 && method == "DELETE" {
        return handle_delete_session(state, source_id);
    }
    if segs.len() == 2 && segs[1] == "metrics" && method == "GET" {
        return handle_session_metrics(state, source_id);
    }
    if segs.len() == 2 && segs[1] == "ingest-metrics" && method == "GET" {
        return handle_ingest_metrics(state, source_id);
    }
    if segs.len() == 2 && segs[1] == "consumers" && method == "POST" {
        return handle_register_consumer(state, source_id, body);
    }
    if segs.len() == 3 && segs[1] == "consumers" && method == "DELETE" {
        return handle_delete_consumer(state, source_id, segs[2]);
    }

    (404, r#"{"error":"not found"}"#.into())
}

fn handle_start_session(state: &ControlState, body: &[u8]) -> (u16, String) {
    let req: StartSessionRequest = match serde_json::from_slice(body) {
        Ok(r) => r,
        Err(_) => return (400, r#"{"error":"invalid JSON"}"#.into()),
    };
    if req.source_id.trim().is_empty() {
        return (400, r#"{"error":"source_id is required"}"#.into());
    }
    // Ephemeral username/secret are only used in memory to start ingest, never logged or persisted.
    let rtsp_url = super::ingest_runner::build_rtsp_url(&req);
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
    let ingest_metrics = Arc::new(IngestMetrics::new());
    let ingest_task = rtsp_url.map(|url| {
        super::ingest_runner::spawn_session_ingest(
            url,
            Arc::clone(&media),
            Arc::clone(&ingest_metrics),
        )
    });
    map.insert(
        req.source_id,
        ManagedSession {
            media,
            ingest_metrics,
            ingest_task,
            compressed_consumers: Vec::new(),
            decoded_keys: HashMap::new(),
        },
    );
    (201, r#"{"status":"started"}"#.into())
}

fn handle_delete_session(state: &ControlState, source_id: &str) -> (u16, String) {
    let removed = state.sessions.write().remove(source_id);
    match removed {
        Some(mut s) => {
            if let Some(handle) = s.ingest_task.take() {
                handle.abort();
            }
            for (cid, key) in s.decoded_keys {
                if let Some(tok) = state.frame_mgr.unregister_consumer(&key, &cid) {
                    let _ = state.frame_mgr.try_expire_idle(&key, tok);
                }
            }
            (204, String::new())
        }
        None => (404, r#"{"error":"session not found"}"#.into()),
    }
}

fn build_session_metrics(s: &ManagedSession) -> SessionMetricsResponse {
    let snap = s.media.snapshot();
    let rx_bytes = snap.hub.rx_bytes_total;
    let tx_bytes = snap.hub.tx_bytes_total;
    SessionMetricsResponse {
        source_id: snap.source_id,
        codec: s.media.codec_name().to_string(),
        health: s.media.health_status(snap.hub.last_packet_age_ms).to_string(),
        stream_epoch: snap.hub.stream_epoch,
        reconnect_count: snap.hub.reconnect_count,
        published_packets: snap.hub.published_packets,
        dropped_packets_total: snap.hub.total_dropped_packets,
        rx_bytes_total: rx_bytes,
        tx_bytes_total: tx_bytes,
        ingest_fps: s.media.ingest_fps(),
        ingest_bitrate_kbps: s.media.bitrate_kbps(rx_bytes),
        egress_bitrate_kbps: s.media.bitrate_kbps(tx_bytes),
        last_packet_age_ms: snap.hub.last_packet_age_ms,
        decoder_active: !s.decoded_keys.is_empty(),
        compressed_consumers: s.compressed_consumers.len(),
        decoded_consumers: s.decoded_keys.len(),
        rtsp_ingest: Some(s.ingest_metrics.snapshot()),
    }
}

fn handle_list_sessions(state: &ControlState) -> (u16, String) {
    let map = state.sessions.read();
    let list: Vec<SessionMetricsResponse> = map.values().map(build_session_metrics).collect();
    (200, serde_json::to_string(&list).unwrap_or_else(|_| "[]".into()))
}

fn handle_session_metrics(state: &ControlState, source_id: &str) -> (u16, String) {
    let map = state.sessions.read();
    let s = match map.get(source_id) {
        Some(s) => s,
        None => return (404, r#"{"error":"session not found"}"#.into()),
    };
    let out = build_session_metrics(s);
    (200, serde_json::to_string(&out).unwrap_or_default())
}

fn handle_ingest_metrics(state: &ControlState, source_id: &str) -> (u16, String) {
    let map = state.sessions.read();
    let s = match map.get(source_id) {
        Some(s) => s,
        None => return (404, r#"{"error":"session not found"}"#.into()),
    };
    let snap = s.ingest_metrics.snapshot();
    (200, serde_json::to_string(&snap).unwrap_or_default())
}

fn handle_register_consumer(state: &ControlState, source_id: &str, body: &[u8]) -> (u16, String) {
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
        match state.frame_mgr.register_consumer(
            source_id,
            s.media.snapshot().codec,
            fmt,
            w,
            h,
            vec![],
            &req.consumer_id,
        ) {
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
    (201, serde_json::to_string(&resp).unwrap_or_default())
}

fn handle_delete_consumer(state: &ControlState, source_id: &str, cid: &str) -> (u16, String) {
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
    (204, String::new())
}

#[cfg(test)]
#[path = "control_api_routes_tests.rs"]
mod tests;
