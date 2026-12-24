//! Shared network bind policy, constant-time token comparison, and per-IP auth rate limiting
//! for HydraCore Rust Data Plane services (WSP :8085 and RTMP :1935).

use std::collections::HashMap;
use std::net::{IpAddr, Ipv4Addr, SocketAddr};
use std::str::FromStr;
use std::time::{Duration, Instant};

use parking_lot::Mutex;
use tokio_tungstenite::tungstenite::handshake::server::Request;

/// Checks whether an IP address is strictly loopback, unmapping IPv4-mapped IPv6 addresses.
pub fn is_loopback_ip(ip: IpAddr) -> bool {
    match ip {
        IpAddr::V4(v4) => v4.is_loopback(),
        IpAddr::V6(v6) => {
            if let Some(v4) = v6.to_ipv4_mapped() {
                v4.is_loopback()
            } else {
                v6.is_loopback()
            }
        }
    }
}

/// Validates a service bind host and port:
/// - Empty / None defaults to 127.0.0.1.
/// - Non-loopback binds (including 0.0.0.0, ::, LAN IPs) require `has_auth == true`.
/// - Invalid IP strings fail closed with an error.
pub fn validate_service_bind(
    bind_host: Option<&str>,
    port: u16,
    has_auth: bool,
) -> Result<SocketAddr, String> {
    let raw = bind_host.unwrap_or("").trim();
    let ip = if raw.is_empty() || raw.eq_ignore_ascii_case("localhost") {
        IpAddr::V4(Ipv4Addr::LOCALHOST)
    } else {
        IpAddr::from_str(raw).map_err(|_| format!("invalid bind address '{}'", raw))?
    };

    if !is_loopback_ip(ip) && !has_auth {
        return Err(format!(
            "refusing to bind non-loopback address {}:{} without authentication configured",
            ip, port
        ));
    }

    Ok(SocketAddr::new(ip, port))
}

/// Constant-time byte slice comparison to prevent timing side-channels on tokens/keys.
pub fn ct_eq(a: &[u8], b: &[u8]) -> bool {
    if a.len() != b.len() {
        return false;
    }
    let mut diff: u8 = 0;
    for (&x, &y) in a.iter().zip(b.iter()) {
        diff |= x ^ y;
    }
    diff == 0
}

/// Extracts a Bearer token from the HTTP Upgrade `Authorization` header (preferred over query params).
pub fn extract_bearer_token(req: &Request) -> Option<String> {
    let hdr = req.headers().get("authorization")?.to_str().ok()?.trim();
    if hdr.len() > 7 && hdr[..7].eq_ignore_ascii_case("bearer ") {
        let tok = hdr[7..].trim();
        if !tok.is_empty() {
            return Some(tok.to_string());
        }
    }
    None
}

/// Per-IP sliding-window failed authentication limiter for WSP handshakes.
pub struct AuthRateLimiter {
    window: Duration,
    max_failures: usize,
    failures: Mutex<HashMap<IpAddr, Vec<Instant>>>,
}

impl AuthRateLimiter {
    pub fn new(window: Duration, max_failures: usize) -> Self {
        Self {
            window,
            max_failures,
            failures: Mutex::new(HashMap::new()),
        }
    }

    pub fn is_limited(&self, ip: IpAddr) -> bool {
        let mut map = self.failures.lock();
        let now = Instant::now();
        if let Some(times) = map.get_mut(&ip) {
            times.retain(|t| now.duration_since(*t) < self.window);
            times.len() >= self.max_failures
        } else {
            false
        }
    }

    pub fn record_failure(&self, ip: IpAddr) {
        let mut map = self.failures.lock();
        let now = Instant::now();
        let entry = map.entry(ip).or_default();
        entry.retain(|t| now.duration_since(*t) < self.window);
        entry.push(now);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_validate_service_bind_policy() {
        let def = validate_service_bind(None, 8085, false).expect("default loopback");
        assert_eq!(def, "127.0.0.1:8085".parse().unwrap());

        assert!(validate_service_bind(Some("::1"), 8085, false).is_ok());
        assert!(validate_service_bind(Some("0.0.0.0"), 8085, false).is_err());
        assert!(validate_service_bind(Some("::"), 8085, false).is_err());
        assert!(validate_service_bind(Some("192.168.1.10"), 1935, false).is_err());
        assert!(validate_service_bind(Some("0.0.0.0"), 8085, true).is_ok());
        assert!(validate_service_bind(Some("not-an-ip"), 8085, true).is_err());
    }

    #[test]
    fn test_ct_eq_and_rate_limiter() {
        assert!(ct_eq(b"secret", b"secret"));
        assert!(!ct_eq(b"secret", b"secrex"));
        assert!(!ct_eq(b"secret", b"short"));

        let rl = AuthRateLimiter::new(Duration::from_secs(60), 2);
        let ip: IpAddr = "192.168.1.50".parse().unwrap();
        assert!(!rl.is_limited(ip));
        rl.record_failure(ip);
        assert!(!rl.is_limited(ip));
        rl.record_failure(ip);
        assert!(rl.is_limited(ip));
    }
}
