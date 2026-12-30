//! Protocol-agnostic reconnection policy, global handshake throttling, and low-bitrate
//! watchdog shared by RTSP/ONVIF ingest and future RTMP consumers.

use std::sync::OnceLock;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use tokio::sync::Semaphore;

pub const INITIAL_BACKOFF: Duration = Duration::from_millis(500);
pub const MAX_BACKOFF: Duration = Duration::from_secs(30);
pub const STABLE_RESET_AFTER: Duration = Duration::from_secs(15);
pub const READ_TIMEOUT: Duration = Duration::from_secs(10);
pub const CONNECT_HANDSHAKE_TIMEOUT: Duration = Duration::from_secs(10);
pub const MAX_CONCURRENT_RECONNECTS: usize = 4;
pub const MIN_HEALTHY_BYTES_PER_SEC: u64 = 1024;
pub const DEGRADED_WINDOW: Duration = Duration::from_secs(10);

static RECONNECT_SEMAPHORE: OnceLock<Semaphore> = OnceLock::new();

/// Global semaphore bounding concurrent upstream connect/handshake attempts so a switch
/// flap or power blink cannot flood CPU/network and starve healthy cameras.
pub fn global_reconnect_semaphore() -> &'static Semaphore {
    RECONNECT_SEMAPHORE.get_or_init(|| Semaphore::new(MAX_CONCURRENT_RECONNECTS))
}

/// Exponential backoff (0.5s -> 30s) with ±20% jitter and stability-gated reset.
#[derive(Debug, Clone)]
pub struct ReconnectPolicy {
    current: Duration,
    attempt: u32,
}

impl Default for ReconnectPolicy {
    fn default() -> Self {
        Self {
            current: INITIAL_BACKOFF,
            attempt: 0,
        }
    }
}

impl ReconnectPolicy {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn attempt(&self) -> u32 {
        self.attempt
    }

    /// Returns the next jittered delay (±20%) and advances the exponential backoff.
    pub fn next_delay(&mut self) -> Duration {
        self.attempt = self.attempt.saturating_add(1);
        let base_ms = self.current.as_millis() as f64;
        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default()
            .subsec_nanos() as u64;
        let hash = nanos.wrapping_mul(6364136223846793005).wrapping_add(self.attempt as u64);
        // Maps [0, 1000) -> [0.80, 1.20]
        let jitter = 0.8 + ((hash % 1001) as f64 / 1000.0) * 0.4;
        let delay = Duration::from_millis((base_ms * jitter).round().max(1.0) as u64);

        let doubled = self.current.saturating_mul(2);
        self.current = doubled.min(MAX_BACKOFF);
        delay
    }

    /// Resets backoff only if the session stayed alive for at least `STABLE_RESET_AFTER`.
    pub fn record_stream_ended(&mut self, stream_duration: Duration) {
        if stream_duration >= STABLE_RESET_AFTER {
            self.current = INITIAL_BACKOFF;
            self.attempt = 0;
        }
    }
}

/// Detects partial instability (trickling packets / micro-stalls) that keep TCP alive
/// without triggering a hard `READ_TIMEOUT`.
#[derive(Debug, Clone)]
pub struct LowBitrateWatchdog {
    window_start: Instant,
    window_bytes: u64,
    min_bytes_per_window: u64,
    window_duration: Duration,
}

impl LowBitrateWatchdog {
    pub fn new(min_bytes_per_sec: u64, window_duration: Duration, now: Instant) -> Self {
        let secs = window_duration.as_secs().max(1);
        Self {
            window_start: now,
            window_bytes: 0,
            min_bytes_per_window: min_bytes_per_sec.saturating_mul(secs),
            window_duration,
        }
    }

    pub fn default_at(now: Instant) -> Self {
        Self::new(MIN_HEALTHY_BYTES_PER_SEC, DEGRADED_WINDOW, now)
    }

    /// Records bytes received at `now`. Returns `true` when a full window ended below threshold.
    pub fn record_bytes(&mut self, n: usize, now: Instant) -> bool {
        self.window_bytes = self.window_bytes.saturating_add(n as u64);
        if now.duration_since(self.window_start) < self.window_duration {
            return false;
        }
        let degraded = self.window_bytes < self.min_bytes_per_window;
        self.window_start = now;
        self.window_bytes = 0;
        degraded
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn backoff_doubles_within_jitter_bounds_and_caps_at_max() {
        let mut p = ReconnectPolicy::new();
        let expected_bases = [500.0, 1000.0, 2000.0, 4000.0, 8000.0, 16000.0, 30000.0, 30000.0];
        for (i, base) in expected_bases.iter().enumerate() {
            let d = p.next_delay().as_millis() as f64;
            let lo = base * 0.8 - 1.0;
            let hi = base * 1.2 + 1.0;
            assert!(d >= lo && d <= hi, "step {} delay {}ms outside [{}, {}]", i, d, lo, hi);
        }
        assert_eq!(p.attempt(), expected_bases.len() as u32);
    }

    #[test]
    fn resets_only_after_stable_window() {
        let mut p = ReconnectPolicy::new();
        let _ = p.next_delay();
        let _ = p.next_delay();
        p.record_stream_ended(Duration::from_secs(5));
        assert_eq!(p.attempt(), 2, "short flap must not reset backoff");

        p.record_stream_ended(STABLE_RESET_AFTER);
        assert_eq!(p.attempt(), 0, "stable session must reset backoff");
        let d = p.next_delay().as_millis() as f64;
        assert!(d >= 399.0 && d <= 601.0, "post-reset delay {}ms out of range", d);
    }

    #[test]
    fn low_bitrate_watchdog_flags_degraded_window_only() {
        let t0 = Instant::now();
        let mut wd = LowBitrateWatchdog::new(1024, Duration::from_secs(10), t0);

        assert!(!wd.record_bytes(20_000, t0 + Duration::from_secs(5)));
        assert!(!wd.record_bytes(10_000, t0 + Duration::from_secs(10)));

        // Trickle: only 2 KB across a full 10s window
        assert!(!wd.record_bytes(1_000, t0 + Duration::from_secs(15)));
        assert!(wd.record_bytes(1_000, t0 + Duration::from_secs(20)));
    }

    #[test]
    fn low_bitrate_watchdog_recovers_after_degraded_window() {
        let t0 = Instant::now();
        let mut wd = LowBitrateWatchdog::new(1024, Duration::from_secs(10), t0);

        // Window 1: degraded (2 KB over 10s)
        assert!(!wd.record_bytes(1_000, t0 + Duration::from_secs(5)));
        assert!(wd.record_bytes(1_000, t0 + Duration::from_secs(10)));

        // Window 2: healthy again (20 KB over 10s) -> must return false
        assert!(!wd.record_bytes(10_000, t0 + Duration::from_secs(15)));
        assert!(!wd.record_bytes(10_000, t0 + Duration::from_secs(20)));
    }

    #[tokio::test]
    async fn global_semaphore_caps_concurrent_handshakes_at_four() {
        use std::sync::atomic::{AtomicUsize, Ordering};
        use std::sync::Arc;

        let in_flight = Arc::new(AtomicUsize::new(0));
        let max_seen = Arc::new(AtomicUsize::new(0));
        let mut handles = Vec::new();

        for _ in 0..12 {
            let inf = Arc::clone(&in_flight);
            let max_s = Arc::clone(&max_seen);
            handles.push(tokio::spawn(async move {
                let _permit = global_reconnect_semaphore().acquire().await.unwrap();
                let cur = inf.fetch_add(1, Ordering::SeqCst) + 1;
                max_s.fetch_max(cur, Ordering::SeqCst);
                tokio::time::sleep(Duration::from_millis(40)).await;
                inf.fetch_sub(1, Ordering::SeqCst);
            }));
        }
        for h in handles {
            h.await.unwrap();
        }
        let observed = max_seen.load(Ordering::SeqCst);
        assert!(observed <= MAX_CONCURRENT_RECONNECTS, "exceeded cap: {}", observed);
        assert_eq!(observed, MAX_CONCURRENT_RECONNECTS, "expected full concurrency saturation");
    }
}
