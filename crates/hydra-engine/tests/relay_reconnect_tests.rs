//! Deterministic integration tests for `run_relay_ingest_with_config`
//! using a local mock RTSP TCP server (EOF, half-open read timeout, micro-stall).

use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;
use std::time::Duration;

use bytes::Bytes;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::{TcpListener, TcpStream};
use tokio::sync::{broadcast, oneshot};

use hydra_engine::rtsp::relay_ingest::{run_relay_ingest_with_config, RelayIngestConfig};

const MOCK_SDP: &str = "v=0\r\nm=video 0 RTP/AVP 96\r\na=rtpmap:96 H264/90000\r\na=control:trackID=0\r\n";

async fn serve_rtsp_handshake(stream: &mut TcpStream) -> bool {
    let mut buf = [0u8; 4096];
    for expected in ["DESCRIBE", "SETUP", "PLAY"] {
        let n = match stream.read(&mut buf).await {
            Ok(0) | Err(_) => return false,
            Ok(n) => n,
        };
        let req = String::from_utf8_lossy(&buf[..n]);
        if !req.starts_with(expected) {
            return false;
        }
        let resp = match expected {
            "DESCRIBE" => format!(
                "RTSP/1.0 200 OK\r\nCSeq: 1\r\nContent-Type: application/sdp\r\nContent-Length: {}\r\n\r\n{}",
                MOCK_SDP.len(),
                MOCK_SDP
            ),
            "SETUP" => "RTSP/1.0 200 OK\r\nCSeq: 3\r\nSession: 12345\r\nTransport: RTP/AVP/TCP;unicast;interleaved=0-1\r\n\r\n".to_string(),
            _ => "RTSP/1.0 200 OK\r\nCSeq: 4\r\nSession: 12345\r\n\r\n".to_string(),
        };
        if stream.write_all(resp.as_bytes()).await.is_err() {
            return false;
        }
    }
    true
}

async fn collect_until(rx: &mut broadcast::Receiver<Bytes>, needle: &[u8], timeout: Duration) -> bool {
    let mut acc = Vec::new();
    let deadline = tokio::time::Instant::now() + timeout;
    while tokio::time::Instant::now() < deadline {
        let rem = deadline.saturating_duration_since(tokio::time::Instant::now());
        match tokio::time::timeout(rem, rx.recv()).await {
            Ok(Ok(pkt)) => {
                acc.extend_from_slice(&pkt);
                if acc.windows(needle.len()).any(|w| w == needle) {
                    return true;
                }
            }
            _ => break,
        }
    }
    false
}

#[tokio::test]
async fn relay_reconnects_after_upstream_eof_and_resumes_packets() {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let conns = Arc::new(AtomicUsize::new(0));
    let conns_srv = Arc::clone(&conns);

    let srv = tokio::spawn(async move {
        while let Ok((mut s, _)) = listener.accept().await {
            let idx = conns_srv.fetch_add(1, Ordering::SeqCst);
            if !serve_rtsp_handshake(&mut s).await {
                continue;
            }
            if idx == 0 {
                let _ = s.write_all(b"PKT1").await;
                drop(s); // abrupt EOF
            } else {
                let _ = s.write_all(b"PKT2").await;
                tokio::time::sleep(Duration::from_secs(2)).await;
                break;
            }
        }
    });

    let (tx, mut rx) = broadcast::channel(64);
    let (sdp_tx, sdp_rx) = oneshot::channel();
    let url = format!("rtsp://{}/mock", addr);
    let cfg = RelayIngestConfig {
        read_timeout: Duration::from_secs(2),
        handshake_timeout: Duration::from_secs(2),
        min_healthy_bytes_per_sec: 1,
        degraded_window: Duration::from_secs(5),
    };

    let task = tokio::spawn(run_relay_ingest_with_config(url, tx, sdp_tx, cfg));
    let sdp = tokio::time::timeout(Duration::from_secs(2), sdp_rx).await.unwrap().unwrap();
    assert!(sdp.contains("m=video"));
    assert!(collect_until(&mut rx, b"PKT1", Duration::from_secs(2)).await);
    assert!(collect_until(&mut rx, b"PKT2", Duration::from_secs(3)).await);
    assert!(conns.load(Ordering::SeqCst) >= 2);

    task.abort();
    srv.abort();
}

#[tokio::test]
async fn relay_reconnects_after_read_timeout_half_open() {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let conns = Arc::new(AtomicUsize::new(0));
    let conns_srv = Arc::clone(&conns);

    let srv = tokio::spawn(async move {
        while let Ok((mut s, _)) = listener.accept().await {
            let idx = conns_srv.fetch_add(1, Ordering::SeqCst);
            if !serve_rtsp_handshake(&mut s).await {
                continue;
            }
            if idx == 0 {
                // Half-open: keep socket open but send zero bytes
                tokio::time::sleep(Duration::from_secs(2)).await;
            } else {
                let _ = s.write_all(b"RECOVERED").await;
                tokio::time::sleep(Duration::from_secs(2)).await;
                break;
            }
        }
    });

    let (tx, mut rx) = broadcast::channel(64);
    let (sdp_tx, _sdp_rx) = oneshot::channel();
    let url = format!("rtsp://{}/mock", addr);
    let cfg = RelayIngestConfig {
        read_timeout: Duration::from_millis(120),
        handshake_timeout: Duration::from_secs(2),
        min_healthy_bytes_per_sec: 1,
        degraded_window: Duration::from_secs(5),
    };

    let task = tokio::spawn(run_relay_ingest_with_config(url, tx, sdp_tx, cfg));
    assert!(collect_until(&mut rx, b"RECOVERED", Duration::from_secs(3)).await);
    assert!(conns.load(Ordering::SeqCst) >= 2);

    task.abort();
    srv.abort();
}

#[tokio::test]
async fn relay_reconnects_after_low_bitrate_micro_stall() {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let conns = Arc::new(AtomicUsize::new(0));
    let conns_srv = Arc::clone(&conns);

    let srv = tokio::spawn(async move {
        while let Ok((mut s, _)) = listener.accept().await {
            let idx = conns_srv.fetch_add(1, Ordering::SeqCst);
            if !serve_rtsp_handshake(&mut s).await {
                continue;
            }
            if idx == 0 {
                // Trickle 10 bytes every 40ms (below 1000 B/s without hitting 500ms read_timeout)
                for _ in 0..10 {
                    if s.write_all(b"0123456789").await.is_err() {
                        break;
                    }
                    tokio::time::sleep(Duration::from_millis(40)).await;
                }
            } else {
                let _ = s.write_all(b"FULL_STREAM_OK").await;
                tokio::time::sleep(Duration::from_secs(2)).await;
                break;
            }
        }
    });

    let (tx, mut rx) = broadcast::channel(64);
    let (sdp_tx, _sdp_rx) = oneshot::channel();
    let url = format!("rtsp://{}/mock", addr);
    let cfg = RelayIngestConfig {
        read_timeout: Duration::from_millis(500),
        handshake_timeout: Duration::from_secs(2),
        min_healthy_bytes_per_sec: 1000,
        degraded_window: Duration::from_millis(150),
    };

    let task = tokio::spawn(run_relay_ingest_with_config(url, tx, sdp_tx, cfg));
    assert!(collect_until(&mut rx, b"FULL_STREAM_OK", Duration::from_secs(3)).await);
    assert!(conns.load(Ordering::SeqCst) >= 2);

    task.abort();
    srv.abort();
}
