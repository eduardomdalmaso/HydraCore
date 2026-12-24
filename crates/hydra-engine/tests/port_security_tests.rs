//! Integration tests for WSP Bearer handshake auth, rate limiting, and RTMP publish key validation.

use std::sync::Arc;
use std::time::Duration;
use tokio::net::TcpListener;
use tokio_tungstenite::tungstenite::client::IntoClientRequest;
use tokio_tungstenite::tungstenite::http::HeaderValue;

use hydra_engine::server::{StreamRegistry, WspServer};

#[tokio::test]
async fn test_wsp_rejects_unauthenticated_and_accepts_bearer_token() {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    drop(listener);

    let registry = Arc::new(StreamRegistry::new());
    let server = Arc::new(
        WspServer::new(addr, Arc::clone(&registry))
            .with_auth_token(Some("wsp-secret-token".to_string())),
    );
    let srv_clone = Arc::clone(&server);
    let handle = tokio::spawn(async move {
        let _ = srv_clone.run().await;
    });
    tokio::time::sleep(Duration::from_millis(40)).await;

    // 1. Without Authorization header -> rejected with 401
    let url = format!("ws://{}/live/cam1", addr);
    let err = tokio_tungstenite::connect_async(&url).await.unwrap_err();
    let err_str = err.to_string();
    assert!(
        err_str.contains("401"),
        "expected HTTP 401 for missing Bearer token, got: {}",
        err_str
    );

    // 2. With valid Authorization: Bearer header -> handshake succeeds
    let mut req = url.into_client_request().unwrap();
    req.headers_mut().insert(
        "Authorization",
        HeaderValue::from_static("Bearer wsp-secret-token"),
    );
    let (ws, resp) = tokio_tungstenite::connect_async(req)
        .await
        .expect("expected authenticated WSP handshake to succeed");
    assert_eq!(resp.status().as_u16(), 101);
    drop(ws);

    server.stop();
    handle.abort();
}
