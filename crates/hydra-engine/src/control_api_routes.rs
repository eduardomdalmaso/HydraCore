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
            ingest_metrics: Arc::new(IngestMetrics::new()),
            compressed_consumers: Vec::new(),
            decoded_keys: HashMap::new(),
        },
    );
    (201, r#"{"status":"started"}"#.into())
}

fn handle_delete_session(state: &ControlState, source_id: &str) -> (u16, String) {
    let removed = state.sessions.write().remove(source_id);
    match removed {
        Some(s) => {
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

fn handle_session_metrics(state: &ControlState, source_id: &str) -> (u16, String) {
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
        ingest_fps: s.media.ingest_fps(),
        decoder_active: !s.decoded_keys.is_empty(),
        compressed_consumers: s.compressed_consumers.len(),
        decoded_consumers: s.decoded_keys.len(),
        rtsp_ingest: Some(s.ingest_metrics.snapshot()),
    };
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
mod tests {
    use super::*;

    #[test]
    fn session_metrics_and_ingest_metrics_expose_live_counters() {
        let state = ControlState::new();
        let (st, _) = dispatch_request(
            &state,
            "POST",
            "/internal/v1/sessions",
            br#"{"source_id":"cam_metrics","codec":"h264"}"#,
        );
        assert_eq!(st, 201);

        let metrics = state.ingest_metrics("cam_metrics").expect("collector present");
        metrics.record_seq_gap(3);
        metrics.record_read_timeout();
        metrics.record_upstream_gap_ms(1200, 500);

        let (st, body) = dispatch_request(
            &state,
            "GET",
            "/internal/v1/sessions/cam_metrics/metrics",
            b"",
        );
        assert_eq!(st, 200);
        let v: serde_json::Value = serde_json::from_str(&body).unwrap();
        assert_eq!(v["source_id"], "cam_metrics");
        assert_eq!(v["rtsp_ingest"]["rtp_seq_gaps"], 1);
        assert_eq!(v["rtsp_ingest"]["rtp_packets_missing_estimate"], 3);
        assert_eq!(v["rtsp_ingest"]["rtsp_read_timeouts"], 1);
        assert_eq!(v["rtsp_ingest"]["upstream_stalls"], 1);

        let (st2, body2) = dispatch_request(
            &state,
            "GET",
            "/internal/v1/sessions/cam_metrics/ingest-metrics",
            b"",
        );
        assert_eq!(st2, 200);
        let v2: serde_json::Value = serde_json::from_str(&body2).unwrap();
        assert_eq!(v2["max_upstream_gap_ms"], 1200);
    }

    #[test]
    fn health_endpoint_reports_ok_and_session_count() {
        let state = ControlState::new();
        let (st, body) = dispatch_request(&state, "GET", "/internal/v1/health", b"");
        assert_eq!(st, 200);
        let v: serde_json::Value = serde_json::from_str(&body).unwrap();
        assert_eq!(v["status"], "ok");
        assert_eq!(v["engine"], "hydra-engine");
        assert_eq!(v["sessions"], 0);
    }

    #[tokio::test]
    async fn probe_and_snapshot_validate_payloads() {
        let state = ControlState::new();
        let (st, _) = dispatch_request_async(&state, "POST", "/internal/v1/probe", b"{").await;
        assert_eq!(st, 400);
        let (st, _) =
            dispatch_request_async(&state, "POST", "/internal/v1/probe", br#"{"url":"  "}"#).await;
        assert_eq!(st, 400);
        let (st, _) =
            dispatch_request_async(&state, "POST", "/internal/v1/snapshot", br#"{"url":""}"#).await;
        assert_eq!(st, 400);
    }

    #[test]
    fn base64_encode_matches_rfc4648() {
        assert_eq!(media_routes::base64_encode(b""), "");
        assert_eq!(media_routes::base64_encode(b"f"), "Zg==");
        assert_eq!(media_routes::base64_encode(b"fo"), "Zm8=");
        assert_eq!(media_routes::base64_encode(b"foo"), "Zm9v");
    }
}
