//! Software decoder admission budget mirroring `CuvidBudget`.
//! Uses `MemAvailable` from `/proc/meminfo` (never `MemFree`) and logical CPU count
//! (`available_parallelism`, never raw `load average` which includes D-state I/O waits).

use std::env;
#[cfg(not(windows))]
use std::fs;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::thread;

use crate::codecs::CodecError;

const DEFAULT_MIN_AVAILABLE_RAM_MB: u64 = 1024;

static ACTIVE_SW_SESSIONS: AtomicUsize = AtomicUsize::new(0);

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct SoftwareBudget {
    pub max_sessions: usize,
    pub min_available_ram_mb: u64,
}

impl Default for SoftwareBudget {
    fn default() -> Self {
        let default_max = thread::available_parallelism()
            .map(|n| n.get())
            .unwrap_or(2)
            .max(2);
        let max_sessions = env::var("HYDRA_MAX_SW_DECODERS")
            .ok()
            .and_then(|v| v.parse().ok())
            .unwrap_or(default_max);
        let min_available_ram_mb = env::var("HYDRA_MIN_AVAILABLE_RAM_MB")
            .ok()
            .and_then(|v| v.parse().ok())
            .unwrap_or(DEFAULT_MIN_AVAILABLE_RAM_MB);
        Self {
            max_sessions,
            min_available_ram_mb,
        }
    }
}

/// RAII lease representing one active FFmpeg software decoder subprocess.
/// Automatically releases the slot on drop (including reconfigure or panic).
#[derive(Debug)]
pub struct SoftwareSessionLease;

impl Drop for SoftwareSessionLease {
    fn drop(&mut self) {
        let _ = ACTIVE_SW_SESSIONS.try_update(Ordering::AcqRel, Ordering::Acquire, |c| {
            c.checked_sub(1)
        });
    }
}

pub fn active_software_sessions() -> usize {
    ACTIVE_SW_SESSIONS.load(Ordering::Acquire)
}

pub fn try_acquire_software_lease(max_sessions: usize) -> Option<SoftwareSessionLease> {
    if max_sessions == 0 {
        return None;
    }
    ACTIVE_SW_SESSIONS
        .try_update(Ordering::AcqRel, Ordering::Acquire, |cur| {
            if cur < max_sessions {
                Some(cur + 1)
            } else {
                None
            }
        })
        .ok()
        .map(|_| SoftwareSessionLease)
}

/// Parses `MemAvailable:` (kB) from Linux `/proc/meminfo` text and returns MiB.
pub fn parse_mem_available_mb(meminfo: &str) -> Option<u64> {
    for line in meminfo.lines() {
        if let Some(rest) = line.strip_prefix("MemAvailable:") {
            let kb = rest.split_whitespace().next()?.parse::<u64>().ok()?;
            return Some(kb / 1024);
        }
    }
    None
}

#[cfg(not(windows))]
pub fn query_mem_available_mb() -> Option<u64> {
    let text = fs::read_to_string("/proc/meminfo").ok()?;
    parse_mem_available_mb(&text)
}

#[cfg(windows)]
pub fn query_mem_available_mb() -> Option<u64> {
    use windows_sys::Win32::System::SystemInformation::{GlobalMemoryStatusEx, MEMORYSTATUSEX};

    let mut status: MEMORYSTATUSEX = unsafe { std::mem::zeroed() };
    status.dwLength = std::mem::size_of::<MEMORYSTATUSEX>() as u32;
    let ok = unsafe { GlobalMemoryStatusEx(&mut status) };
    if ok == 0 {
        return None;
    }
    Some(status.ullAvailPhys / (1024 * 1024))
}

/// Checks `MemAvailable` and session count, returning a RAII lease or an explicit `BackendError`.
pub fn acquire_software_budget(
    budget: SoftwareBudget,
    available_ram_mb: Option<u64>,
) -> Result<SoftwareSessionLease, CodecError> {
    if let Some(avail_mb) = available_ram_mb {
        if avail_mb < budget.min_available_ram_mb {
            return Err(CodecError::BackendError(format!(
                "insufficient MemAvailable for software decoder ({} MB < {} MB budget)",
                avail_mb, budget.min_available_ram_mb
            )));
        }
    }
    try_acquire_software_lease(budget.max_sessions).ok_or_else(|| {
        CodecError::BackendError(format!(
            "software decoder budget reached ({} active / {} max)",
            active_software_sessions(),
            budget.max_sessions
        ))
    })
}
