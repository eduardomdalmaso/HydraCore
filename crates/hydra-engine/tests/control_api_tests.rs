//! Marco 3 integration tests for Rust UDS Control API (0600 socket, SO_PEERCRED,
//! stale socket cleanup, live socket protection, session/consumer lifecycle, zero secret exposure).

#[cfg(unix)]
mod unix_tests {
    use std::os::unix::fs::PermissionsExt;
    use std::sync::Arc;
    use std::time::Duration;

    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    use tokio::net::UnixStream;

    use hydra_engine::control_api::{bind_secure_uds, ControlApiServer, ControlState};

    async fn uds_request(sock_path: &std::path::Path, method: &str, path: &str, body: &str) -> String {
        let mut stream = UnixStream::connect(sock_path).await.expect("connect uds");
        let req = format!(
            "{} {} HTTP/1.1\r\nHost: hydra-engine.local\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
            method,
            path,
            body.len(),
            body
        );
        stream.write_all(req.as_bytes()).await.unwrap();
        let mut resp = String::new();
        stream.read_to_string(&mut resp).await.unwrap();
        resp
    }

    #[tokio::test]
    async fn test_uds_control_api_permissions_lifecycle_and_no_secret_leak() {
        let dir = tempfile::tempdir().unwrap();
        let sock_dir = dir.path().join("sock");
        let sock_path = sock_dir.join("hydra.sock");

        let state = Arc::new(ControlState::new());
        let srv = Arc::new(ControlApiServer::new(sock_path.clone(), Arc::clone(&state)));
        let srv_clone = Arc::clone(&srv);
        let handle = tokio::spawn(async move {
            let _ = srv_clone.run().await;
        });
        tokio::time::sleep(Duration::from_millis(50)).await;

        // Verify directory 0700 and socket 0600 permissions
        let dir_mode = std::fs::metadata(&sock_dir).unwrap().permissions().mode() & 0o777;
        let sock_mode = std::fs::metadata(&sock_path).unwrap().permissions().mode() & 0o777;
        assert_eq!(dir_mode, 0o700, "socket dir must be 0700");
        assert_eq!(sock_mode, 0o600, "socket file must be 0600");

        // Attempting to bind over an ACTIVE socket must fail (refuses to unlink live socket!)
        assert!(bind_secure_uds(&sock_path).is_err());

        // Start session with ephemeral credential
        let start_body = r#"{"source_id":"cam_uds_1","codec":"h264","username":"admin","secret":"ultra-secret-999"}"#;
        let r1 = uds_request(&sock_path, "POST", "/internal/v1/sessions", start_body).await;
        assert!(r1.starts_with("HTTP/1.1 201"), "unexpected response: {}", r1);

        // Register 1 compressed + 2 decoded consumers (shared decoder + same SHM key)
        let rc = uds_request(
            &sock_path,
            "POST",
            "/internal/v1/sessions/cam_uds_1/consumers",
            r#"{"consumer_id":"wsp_1","representation":"compressed"}"#,
        )
        .await;
        assert!(rc.starts_with("HTTP/1.1 201"));

        let rd1 = uds_request(
            &sock_path,
            "POST",
            "/internal/v1/sessions/cam_uds_1/consumers",
            r#"{"consumer_id":"ai_1","representation":"decoded","pixel_format":"nv12","width":64,"height":36}"#,
        )
        .await;
        let rd2 = uds_request(
            &sock_path,
            "POST",
            "/internal/v1/sessions/cam_uds_1/consumers",
            r#"{"consumer_id":"ai_2","representation":"decoded","pixel_format":"nv12","width":64,"height":36}"#,
        )
        .await;
        assert!(rd1.starts_with("HTTP/1.1 201") && rd2.starts_with("HTTP/1.1 201"));
        assert!(rd1.contains("cam_uds_1_nv12_64x36_g1") && rd2.contains("cam_uds_1_nv12_64x36_g1"));

        // Metrics must NEVER expose ephemeral credentials
        let rm = uds_request(&sock_path, "GET", "/internal/v1/sessions/cam_uds_1/metrics", "").await;
        assert!(rm.starts_with("HTTP/1.1 200"));
        assert!(!rm.contains("ultra-secret-999") && !rm.contains("admin"));
        assert!(rm.contains(r#""compressed_consumers":1"#) && rm.contains(r#""decoded_consumers":2"#));

        // Delete session cleanly
        let rdel = uds_request(&sock_path, "DELETE", "/internal/v1/sessions/cam_uds_1", "").await;
        assert!(rdel.starts_with("HTTP/1.1 204"));
        assert_eq!(state.session_count(), 0);

        handle.abort();
    }
}
