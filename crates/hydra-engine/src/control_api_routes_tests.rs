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

#[test]
fn list_sessions_reflects_create_and_delete() {
    let state = ControlState::new();
    let (st0, body0) = dispatch_request(&state, "GET", "/internal/v1/sessions", b"");
    assert_eq!(st0, 200);
    let arr0: Vec<serde_json::Value> = serde_json::from_str(&body0).unwrap();
    assert!(arr0.is_empty());

    assert_eq!(
        dispatch_request(
            &state,
            "POST",
            "/internal/v1/sessions",
            br#"{"source_id":"cam_a","codec":"h264"}"#
        )
        .0,
        201
    );
    assert_eq!(
        dispatch_request(
            &state,
            "POST",
            "/internal/v1/sessions",
            br#"{"source_id":"cam_b","codec":"h265"}"#
        )
        .0,
        201
    );

    let (st1, body1) = dispatch_request(&state, "GET", "/internal/v1/sessions", b"");
    assert_eq!(st1, 200);
    let arr1: Vec<serde_json::Value> = serde_json::from_str(&body1).unwrap();
    assert_eq!(arr1.len(), 2);

    assert_eq!(
        dispatch_request(&state, "DELETE", "/internal/v1/sessions/cam_a", b"").0,
        204
    );
    let (st2, body2) = dispatch_request(&state, "GET", "/internal/v1/sessions", b"");
    assert_eq!(st2, 200);
    let arr2: Vec<serde_json::Value> = serde_json::from_str(&body2).unwrap();
    assert_eq!(arr2.len(), 1);
    assert_eq!(arr2[0]["source_id"], "cam_b");
}

#[tokio::test]
async fn start_session_with_host_streams_live_metrics_and_delete_aborts() {
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    use tokio::net::TcpListener;

    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let port = listener.local_addr().unwrap().port();

    let server_task = tokio::spawn(async move {
        let Ok((mut sock, _)) = listener.accept().await else {
            return;
        };
        let mut buf = [0u8; 2048];
        for step in 0..3 {
            let n = sock.read(&mut buf).await.unwrap_or(0);
            if n == 0 {
                return;
            }
            let resp = match step {
                0 => "RTSP/1.0 200 OK\r\nCSeq: 1\r\nContent-Type: application/sdp\r\nContent-Length: 42\r\n\r\nv=0\r\nm=video 0 RTP/AVP 96\r\na=rtpmap:96 H264\r\n",
                1 => "RTSP/1.0 200 OK\r\nCSeq: 2\r\nSession: mock-sess\r\n\r\n",
                _ => "RTSP/1.0 200 OK\r\nCSeq: 3\r\nSession: mock-sess\r\n\r\n",
            };
            if sock.write_all(resp.as_bytes()).await.is_err() {
                return;
            }
        }
        // Send 3 RFC 2326 interleaved RTP packets (header 12 bytes + 16 payload bytes).
        for seq in 1u16..=3u16 {
            let mut pkt = vec![b'$', 0, 0, 28, 0x80, 96];
            pkt.extend_from_slice(&seq.to_be_bytes());
            pkt.extend_from_slice(&[0, 0, 0, 1]); // ts
            pkt.extend_from_slice(&0x11223344u32.to_be_bytes()); // ssrc
            pkt.extend_from_slice(&[0x55u8; 16]);
            if sock.write_all(&pkt).await.is_err() {
                return;
            }
        }
        tokio::time::sleep(std::time::Duration::from_secs(2)).await;
    });

    let state = ControlState::new();
    let payload = serde_json::json!({
        "source_id": "cam_live",
        "kind": "rtsp",
        "codec": "h264",
        "host_ip": "127.0.0.1",
        "port": port,
        "path": "/stream1"
    });
    let (st, _) = dispatch_request(&state, "POST", "/internal/v1/sessions", payload.to_string().as_bytes());
    assert_eq!(st, 201);

    let mut ok = false;
    for _ in 0..40 {
        let (_, body) = dispatch_request(&state, "GET", "/internal/v1/sessions/cam_live/metrics", b"");
        let v: serde_json::Value = serde_json::from_str(&body).unwrap();
        if v["rtsp_ingest"]["rtp_packets_received"].as_u64().unwrap_or(0) >= 3 {
            assert!(v["rx_bytes_total"].as_u64().unwrap() >= 96);
            assert_eq!(v["health"], "healthy");
            ok = true;
            break;
        }
        tokio::time::sleep(std::time::Duration::from_millis(50)).await;
    }
    assert!(ok, "expected live RTP metrics from mock RTSP server");

    assert_eq!(dispatch_request(&state, "DELETE", "/internal/v1/sessions/cam_live", b"").0, 204);
    server_task.abort();
}
