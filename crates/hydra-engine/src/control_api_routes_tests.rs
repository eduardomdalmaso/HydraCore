//! Unit tests for Control API routes and live session metrics.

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

#[test]
fn session_metrics_report_codec_health_and_fanout_bytes() {
    let state = ControlState::new();
    let (st, _) = dispatch_request(
        &state,
        "POST",
        "/internal/v1/sessions",
        br#"{"source_id":"cam_wave2","codec":"h265"}"#,
    );
    assert_eq!(st, 201);

    let (st0, body0) =
        dispatch_request(&state, "GET", "/internal/v1/sessions/cam_wave2/metrics", b"");
    assert_eq!(st0, 200);
    let v0: serde_json::Value = serde_json::from_str(&body0).unwrap();
    assert_eq!(v0["codec"], "h265");
    assert_eq!(v0["health"], "unhealthy");
    assert!(v0.get("last_packet_age_ms").is_none());

    let media = Arc::clone(&state.sessions.read().get("cam_wave2").unwrap().media);
    let _sub1 = media.subscribe_compressed("c1", 8);
    let _sub2 = media.subscribe_compressed("c2", 8);
    let payload = vec![0xAAu8; 1024];
    media.push_auxiliary_packet(
        crate::media::MediaTrackKind::Audio,
        CodecKind::Aac,
        crate::media::PayloadFormat::Raw,
        0,
        0,
        20,
        crate::media::Timebase::RTMP_1KHZ,
        payload,
    );

    let (st1, body1) =
        dispatch_request(&state, "GET", "/internal/v1/sessions/cam_wave2/metrics", b"");
    assert_eq!(st1, 200);
    let v1: serde_json::Value = serde_json::from_str(&body1).unwrap();
    assert_eq!(v1["codec"], "h265");
    assert_eq!(v1["health"], "healthy");
    assert_eq!(v1["rx_bytes_total"], 1024);
    assert_eq!(v1["tx_bytes_total"], 2048);
    assert!(v1["last_packet_age_ms"].as_u64().is_some());
    assert!(v1["ingest_bitrate_kbps"].as_f64().unwrap() > 0.0);
    assert!(v1["egress_bitrate_kbps"].as_f64().unwrap() > 0.0);
}
