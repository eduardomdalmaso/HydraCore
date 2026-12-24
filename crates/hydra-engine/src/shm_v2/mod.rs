//! SHM v2 Zero-Copy Ring Buffer using strict Reader Pin/Refcount ownership per slot.
//! Zero concurrent read/write on non-atomic payload bytes (zero data race / UB by construction).

pub mod lease;
pub mod reader;
pub mod writer;

use std::io;
use std::path::PathBuf;
use std::sync::atomic::{AtomicU32, AtomicU64};

use crate::media::types::Timebase;

pub const HYDRA_SHM_V2_VERSION: u32 = 2;
pub const DEFAULT_V2_SLOTS: usize = 8;

pub const SHM_STATE_OPEN: u32 = 0;
pub const SHM_STATE_CLOSING: u32 = 1;
pub const SHM_STATE_CLOSED: u32 = 2;

pub const SLOT_FREE: u32 = 0;
pub const SLOT_WRITING: u32 = 1;
pub const SLOT_READY: u32 = 2;

pub const FRAME_FLAG_DISCONTINUITY: u32 = 1 << 0;
pub const FRAME_FLAG_KEYFRAME: u32 = 1 << 1;

pub use reader::ShmV2Reader;
pub use writer::ShmV2Writer;

/// Global SHM v2 header (strictly 64 bytes, 64-byte aligned).
#[repr(C, align(64))]
pub struct ShmV2Header {
    pub magic: u32,
    pub version: u32,
    pub width: u32,
    pub height: u32,
    pub format_id: u32,
    pub stride: u32,
    pub slot_count: u32,
    pub slot_size: u32,
    pub write_seq: AtomicU64,
    pub notify_seq: AtomicU32,
    pub state: AtomicU32,
    pub stream_epoch: AtomicU64,
    pub generation: u32,
    pub latest_slot: AtomicU32,
}

/// Slot header for SHM v2 (strictly 64 bytes, 64-byte aligned).
#[repr(C, align(64))]
pub struct ShmV2SlotHeader {
    pub slot_seq: AtomicU64,
    pub pin_count: AtomicU32,
    pub slot_state: AtomicU32,
    pub pts: i64,
    pub dts: i64,
    pub tb_num: u32,
    pub tb_den: u32,
    pub timestamp_us: u64,
    pub payload_size: u32,
    pub flags: u32,
    pub generation_and_epoch: u64, // upper 32: generation, lower 32: stream_epoch
}

const _: () = {
    assert!(std::mem::size_of::<ShmV2Header>() == 64);
    assert!(std::mem::size_of::<ShmV2SlotHeader>() == 64);
    assert!(std::mem::align_of::<ShmV2Header>() == 64);
    assert!(std::mem::align_of::<ShmV2SlotHeader>() == 64);
};

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ShmV2FrameMeta {
    pub seq: u64,
    pub pts: i64,
    pub dts: i64,
    pub timebase: Timebase,
    pub timestamp_us: u64,
    pub width: u32,
    pub height: u32,
    pub format_id: u32,
    pub stride: u32,
    pub payload_size: u32,
    pub flags: u32,
    pub generation: u32,
    pub stream_epoch: u32,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ShmV2Error {
    Closed,
    LeaseTableFull,
    InvalidHeader(String),
    PayloadTooLarge { size: usize, max: usize },
    Io(String),
}

impl From<io::Error> for ShmV2Error {
    fn from(e: io::Error) -> Self {
        Self::Io(e.to_string())
    }
}

pub fn shm_v2_path(key: &str) -> PathBuf {
    #[cfg(target_os = "linux")]
    {
        if std::path::Path::new("/dev/shm").is_dir() {
            return PathBuf::from(format!("/dev/shm/hydra_v2_{}", key));
        }
    }
    std::env::temp_dir().join(format!("hydra_v2_{}", key))
}

#[inline]
pub(crate) fn align_up_64(n: usize) -> usize {
    (n + 63) & !63
}
