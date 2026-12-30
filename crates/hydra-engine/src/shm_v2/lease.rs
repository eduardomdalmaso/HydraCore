//! Flock-backed per-reader lease table for deterministic SIGKILL pin recovery in SHM v2.
//!
//! Key invariants:
//! - Zero PID reuse: ownership is tied to an open file description holding `flock(LOCK_EX|LOCK_NB)`.
//!   When a reader dies via SIGKILL, the Linux kernel atomically closes its FD and releases the lock.
//! - Zero crash window: `entry.pinned_mask` is the single source of truth for leased readers
//!   (one atomic word, no dual counter with `slot.pin_count`).
//! - Dekker / Store-Buffering safety: `pin_slot` uses `Ordering::SeqCst` paired with `SeqCst`
//!   in `ShmV2Writer::try_claim_slot()`. Unpin uses `Ordering::Release`.
//! - Dead `ACTIVE` entries with `pinned_mask == 0` never leak: `acquire_lease()` attempts
//!   `flock(LOCK_EX|LOCK_NB)` directly across `0..MAX_LEASE_READERS`.

use std::fs::{File, OpenOptions};
#[cfg(unix)]
use std::os::unix::io::AsRawFd;
#[cfg(windows)]
use std::os::windows::io::AsRawHandle;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU32, AtomicU64, Ordering};

use memmap2::{MmapMut, MmapOptions};

use crate::shm_v2::ShmV2Error;

pub const MAX_LEASE_READERS: usize = 64;
pub const MAX_LEASE_SLOTS: usize = 64;

pub const LEASE_FREE: u32 = 0;
pub const LEASE_ACTIVE: u32 = 1;

/// One cache-line-aligned reader lease entry (strictly 64 bytes).
#[repr(C, align(64))]
pub struct LeaseEntry {
    pub state: AtomicU32,
    pub generation: AtomicU32,
    pub pinned_mask: AtomicU64,
    pub _pad: [u8; 48],
}

const _: () = {
    assert!(std::mem::size_of::<LeaseEntry>() == 64);
    assert!(std::mem::align_of::<LeaseEntry>() == 64);
};

pub fn lease_table_path(shm_path: &Path) -> PathBuf {
    PathBuf::from(format!("{}.leases", shm_path.display()))
}

pub fn lease_lock_path(shm_path: &Path, idx: usize) -> PathBuf {
    PathBuf::from(format!("{}.l{}", shm_path.display(), idx))
}

#[cfg(unix)]
fn try_flock_exclusive(file: &File) -> bool {
    let rc = unsafe { libc::flock(file.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) };
    rc == 0
}

#[cfg(unix)]
fn unlock_flock(file: &File) {
    unsafe {
        let _ = libc::flock(file.as_raw_fd(), libc::LOCK_UN);
    }
}

#[cfg(windows)]
fn try_flock_exclusive(file: &File) -> bool {
    use windows_sys::Win32::Storage::FileSystem::{
        LockFileEx, LOCKFILE_EXCLUSIVE_LOCK, LOCKFILE_FAIL_IMMEDIATELY,
    };
    use windows_sys::Win32::System::IO::OVERLAPPED;

    let mut ov: OVERLAPPED = unsafe { std::mem::zeroed() };
    let rc = unsafe {
        LockFileEx(
            file.as_raw_handle() as _,
            LOCKFILE_EXCLUSIVE_LOCK | LOCKFILE_FAIL_IMMEDIATELY,
            0,
            1,
            0,
            &mut ov,
        )
    };
    rc != 0
}

#[cfg(windows)]
fn unlock_flock(file: &File) {
    use windows_sys::Win32::Storage::FileSystem::UnlockFileEx;
    use windows_sys::Win32::System::IO::OVERLAPPED;

    let mut ov: OVERLAPPED = unsafe { std::mem::zeroed() };
    unsafe {
        let _ = UnlockFileEx(file.as_raw_handle() as _, 0, 1, 0, &mut ov);
    }
}

pub struct LeaseTable {
    shm_path: PathBuf,
    table_path: PathBuf,
    mmap: MmapMut,
    _file: File,
}

unsafe impl Send for LeaseTable {}
unsafe impl Sync for LeaseTable {}

impl LeaseTable {
    pub fn create(shm_path: &Path, generation: u32) -> Result<Self, ShmV2Error> {
        let table_path = lease_table_path(shm_path);
        let total = MAX_LEASE_READERS * std::mem::size_of::<LeaseEntry>();
        let file = OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&table_path)?;
        file.set_len(total as u64)?;
        let mut mmap = unsafe { MmapOptions::new().map_mut(&file)? };

        for i in 0..MAX_LEASE_READERS {
            let off = i * std::mem::size_of::<LeaseEntry>();
            let e = unsafe { &mut *(mmap.as_mut_ptr().add(off) as *mut LeaseEntry) };
            e.state = AtomicU32::new(LEASE_FREE);
            e.generation = AtomicU32::new(generation);
            e.pinned_mask = AtomicU64::new(0);
            e._pad = [0u8; 48];
        }

        Ok(Self {
            shm_path: shm_path.to_path_buf(),
            table_path,
            mmap,
            _file: file,
        })
    }

    pub fn open(shm_path: &Path) -> Result<Self, ShmV2Error> {
        let table_path = lease_table_path(shm_path);
        let file = OpenOptions::new().read(true).write(true).open(&table_path)?;
        let mmap = unsafe { MmapOptions::new().map_mut(&file)? };
        let expected = MAX_LEASE_READERS * std::mem::size_of::<LeaseEntry>();
        if mmap.len() < expected {
            return Err(ShmV2Error::InvalidHeader(format!(
                "lease table too small: {} < {}",
                mmap.len(),
                expected
            )));
        }
        Ok(Self {
            shm_path: shm_path.to_path_buf(),
            table_path,
            mmap,
            _file: file,
        })
    }

    #[inline]
    fn entry(&self, idx: usize) -> &LeaseEntry {
        let off = idx * std::mem::size_of::<LeaseEntry>();
        unsafe { &*(self.mmap.as_ptr().add(off) as *const LeaseEntry) }
    }

    /// Hot-path check (zero syscalls). Uses `Ordering::SeqCst` to pair with `pin_slot`.
    pub fn is_slot_pinned_seq_cst(&self, slot_idx: usize) -> bool {
        if slot_idx >= MAX_LEASE_SLOTS {
            return false;
        }
        let bit = 1u64 << slot_idx;
        for i in 0..MAX_LEASE_READERS {
            let e = self.entry(i);
            if e.state.load(Ordering::Acquire) == LEASE_ACTIVE
                && (e.pinned_mask.load(Ordering::SeqCst) & bit) != 0
            {
                return true;
            }
        }
        false
    }

    /// Reclaims any dead reader leases currently pinning `slot_idx` via non-blocking `flock`.
    /// Never touches entries whose owner still holds the kernel lock.
    pub fn reclaim_dead_for_slot(&self, slot_idx: usize) -> u64 {
        if slot_idx >= MAX_LEASE_SLOTS {
            return 0;
        }
        let bit = 1u64 << slot_idx;
        let mut reclaimed = 0u64;
        for i in 0..MAX_LEASE_READERS {
            let e = self.entry(i);
            if e.state.load(Ordering::Acquire) != LEASE_ACTIVE {
                continue;
            }
            if (e.pinned_mask.load(Ordering::Acquire) & bit) == 0 {
                continue;
            }
            let lpath = lease_lock_path(&self.shm_path, i);
            let Ok(file) = OpenOptions::new().read(true).write(true).open(&lpath) else {
                continue;
            };
            if try_flock_exclusive(&file) {
                e.pinned_mask.store(0, Ordering::Release);
                e.state.store(LEASE_FREE, Ordering::Release);
                unlock_flock(&file);
                reclaimed += 1;
            }
        }
        reclaimed
    }

    /// Acquires a reader lease directly by probing `flock(LOCK_EX|LOCK_NB)` on `0..MAX_LEASE_READERS`.
    /// Reclaims dead entries automatically even when `state == ACTIVE && pinned_mask == 0`.
    pub fn acquire_lease(&self, generation: u32) -> Result<ReaderLeaseGuard, ShmV2Error> {
        for i in 0..MAX_LEASE_READERS {
            let lpath = lease_lock_path(&self.shm_path, i);
            let Ok(file) = OpenOptions::new()
                .read(true)
                .write(true)
                .create(true)
                .open(&lpath)
            else {
                continue;
            };
            if !try_flock_exclusive(&file) {
                continue;
            }
            let e = self.entry(i);
            e.pinned_mask.store(0, Ordering::Release);
            e.generation.store(generation, Ordering::Release);
            e.state.store(LEASE_ACTIVE, Ordering::Release);

            // Duplicate mmap view owned by the guard so it stays independent of LeaseTable.
            let table_file = OpenOptions::new()
                .read(true)
                .write(true)
                .open(&self.table_path)?;
            let mmap = unsafe { MmapOptions::new().map_mut(&table_file)? };
            return Ok(ReaderLeaseGuard {
                idx: i,
                mmap,
                _table_file: table_file,
                lock_file: file,
            });
        }
        Err(ShmV2Error::LeaseTableFull)
    }

    pub fn remove_files(&self) {
        let _ = std::fs::remove_file(&self.table_path);
        for i in 0..MAX_LEASE_READERS {
            let _ = std::fs::remove_file(lease_lock_path(&self.shm_path, i));
        }
    }
}

pub struct ReaderLeaseGuard {
    pub idx: usize,
    mmap: MmapMut,
    _table_file: File,
    lock_file: File,
}

unsafe impl Send for ReaderLeaseGuard {}

impl ReaderLeaseGuard {
    #[inline]
    fn entry(&self) -> &LeaseEntry {
        let off = self.idx * std::mem::size_of::<LeaseEntry>();
        unsafe { &*(self.mmap.as_ptr().add(off) as *const LeaseEntry) }
    }

    /// Acquires slot pin bit with `SeqCst` (pairs with `ShmV2Writer::try_claim_slot`).
    #[inline]
    pub fn pin_slot(&self, slot_idx: usize) {
        debug_assert!(slot_idx < MAX_LEASE_SLOTS);
        let bit = 1u64 << slot_idx;
        self.entry().pinned_mask.fetch_or(bit, Ordering::SeqCst);
    }

    /// Releases slot pin bit with `Release`.
    #[inline]
    pub fn unpin_slot(&self, slot_idx: usize) {
        debug_assert!(slot_idx < MAX_LEASE_SLOTS);
        let bit = 1u64 << slot_idx;
        self.entry().pinned_mask.fetch_and(!bit, Ordering::Release);
    }
}

impl Drop for ReaderLeaseGuard {
    fn drop(&mut self) {
        let e = self.entry();
        e.pinned_mask.store(0, Ordering::Release);
        e.state.store(LEASE_FREE, Ordering::Release);
        unlock_flock(&self.lock_file);
    }
}
