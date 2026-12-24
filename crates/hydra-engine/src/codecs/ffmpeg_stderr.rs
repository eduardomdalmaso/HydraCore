//! Bounded 64 KB stderr ring buffer drained on a dedicated background thread
//! to prevent FFmpeg pipe deadlocks and unbounded RAM growth on corrupt streams.

use std::collections::VecDeque;
use std::io::Read;
use std::process::ChildStderr;
use std::sync::Arc;
use std::thread::{self, JoinHandle};

use parking_lot::Mutex;

pub const MAX_STDERR_BYTES: usize = 64 * 1024;

#[derive(Clone)]
pub struct StderrRing {
    inner: Arc<Mutex<VecDeque<u8>>>,
    max_bytes: usize,
}

impl StderrRing {
    pub fn new(max_bytes: usize) -> Self {
        let cap = max_bytes.max(64);
        Self {
            inner: Arc::new(Mutex::new(VecDeque::with_capacity(cap.min(MAX_STDERR_BYTES)))),
            max_bytes: cap,
        }
    }

    pub fn push_bytes(&self, data: &[u8]) {
        if data.is_empty() {
            return;
        }
        let mut buf = self.inner.lock();
        if data.len() >= self.max_bytes {
            buf.clear();
            let start = data.len() - self.max_bytes;
            buf.extend(&data[start..]);
            return;
        }
        let overflow = (buf.len() + data.len()).saturating_sub(self.max_bytes);
        if overflow > 0 {
            buf.drain(0..overflow);
        }
        buf.extend(data);
    }

    pub fn len(&self) -> usize {
        self.inner.lock().len()
    }

    pub fn is_empty(&self) -> bool {
        self.inner.lock().is_empty()
    }

    pub fn tail(&self) -> String {
        let buf = self.inner.lock();
        let bytes: Vec<u8> = buf.iter().copied().collect();
        String::from_utf8_lossy(&bytes).into_owned()
    }

    pub fn spawn_drain(stderr: ChildStderr, max_bytes: usize) -> (Self, JoinHandle<()>) {
        let ring = Self::new(max_bytes);
        let ring_clone = ring.clone();
        let handle = thread::spawn(move || {
            let mut reader = stderr;
            let mut tmp = [0u8; 4096];
            loop {
                match reader.read(&mut tmp) {
                    Ok(0) => break,
                    Ok(n) => ring_clone.push_bytes(&tmp[..n]),
                    Err(_) => break,
                }
            }
        });
        (ring, handle)
    }
}
