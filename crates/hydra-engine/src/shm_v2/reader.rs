//! SHM v2 Reader acquiring per-slot pins before copying payload (zero data race).

use std::fs::{File, OpenOptions};
use std::path::PathBuf;
use std::sync::atomic::Ordering;
use std::time::Duration;

use memmap2::{MmapMut, MmapOptions};

use crate::media::types::Timebase;
use crate::shm::HYDRA_MAGIC;
use crate::shm_v2::lease::{LeaseTable, ReaderLeaseGuard};
use crate::shm_v2::{
    shm_v2_path, ShmV2Error, ShmV2FrameMeta, ShmV2Header, ShmV2SlotHeader, HYDRA_SHM_V2_VERSION,
    SHM_STATE_CLOSED, SLOT_READY,
};

pub struct ShmV2Reader {
    mmap: MmapMut,
    slot_count: usize,
    slot_size: usize,
    last_seq: u64,
    lease: Option<ReaderLeaseGuard>,
    _file: File,
}

unsafe impl Send for ShmV2Reader {}

impl ShmV2Reader {
    pub fn open_path(path: PathBuf) -> Result<Self, ShmV2Error> {
        let file = OpenOptions::new().read(true).write(true).open(&path)?;
        let mmap = unsafe { MmapOptions::new().map_mut(&file)? };
        if mmap.len() < 64 {
            return Err(ShmV2Error::InvalidHeader("file smaller than 64 bytes".into()));
        }
        let hdr = unsafe { &*(mmap.as_ptr() as *const ShmV2Header) };
        if hdr.magic != HYDRA_MAGIC || hdr.version != HYDRA_SHM_V2_VERSION {
            return Err(ShmV2Error::InvalidHeader("magic/version mismatch".into()));
        }
        let lease = LeaseTable::open(&path)?.acquire_lease(hdr.generation)?;
        Ok(Self {
            slot_count: hdr.slot_count as usize,
            slot_size: hdr.slot_size as usize,
            last_seq: 0,
            lease: Some(lease),
            mmap,
            _file: file,
        })
    }

    pub fn open(key: &str) -> Result<Self, ShmV2Error> {
        Self::open_path(shm_v2_path(key))
    }

    /// Reads the latest READY frame using reader pin/refcount (zero data race on payload).
    pub fn read_latest(&mut self, out: &mut Vec<u8>) -> Result<Option<ShmV2FrameMeta>, ShmV2Error> {
        self.read_latest_with_hook(out, || {})
    }

    pub fn read_latest_with_hook<F: FnOnce()>(
        &mut self,
        out: &mut Vec<u8>,
        while_pinned: F,
    ) -> Result<Option<ShmV2FrameMeta>, ShmV2Error> {
        let hdr = unsafe { &*(self.mmap.as_ptr() as *const ShmV2Header) };
        if hdr.state.load(Ordering::Acquire) == SHM_STATE_CLOSED {
            return Err(ShmV2Error::Closed);
        }

        let wseq = hdr.write_seq.load(Ordering::Acquire);
        if wseq == 0 || wseq <= self.last_seq {
            return Ok(None);
        }

        for _ in 0..3 {
            let idx = hdr.latest_slot.load(Ordering::Acquire) as usize;
            if idx >= self.slot_count {
                continue;
            }
            let slot_off = 64 + idx * self.slot_size;
            let sh = unsafe { &*(self.mmap.as_ptr().add(slot_off) as *const ShmV2SlotHeader) };

            // Dekker / Store-Buffering handshake: acquire pin (SeqCst) BEFORE reading slot_state (SeqCst).
            if let Some(ref l) = self.lease {
                l.pin_slot(idx);
            } else {
                sh.pin_count.fetch_add(1, Ordering::SeqCst);
            }
            let unpin = |lease_opt: &Option<ReaderLeaseGuard>| {
                if let Some(ref l) = lease_opt {
                    l.unpin_slot(idx);
                } else {
                    sh.pin_count.fetch_sub(1, Ordering::Release);
                }
            };
            if sh.slot_state.load(Ordering::SeqCst) != SLOT_READY {
                unpin(&self.lease);
                continue;
            }
            let seq = sh.slot_seq.load(Ordering::Acquire);
            if seq == 0 || seq <= self.last_seq {
                unpin(&self.lease);
                return Ok(None);
            }
            let psize = sh.payload_size as usize;
            if psize > self.slot_size - 64 {
                unpin(&self.lease);
                return Err(ShmV2Error::InvalidHeader("payload_size exceeds slot".into()));
            }

            while_pinned();

            out.clear();
            out.reserve(psize);
            unsafe {
                let src = self.mmap.as_ptr().add(slot_off + 64);
                std::ptr::copy_nonoverlapping(src, out.as_mut_ptr(), psize);
                out.set_len(psize);
            }

            let meta = ShmV2FrameMeta {
                seq,
                pts: sh.pts,
                dts: sh.dts,
                timebase: Timebase { num: sh.tb_num, den: sh.tb_den },
                timestamp_us: sh.timestamp_us,
                width: hdr.width,
                height: hdr.height,
                format_id: hdr.format_id,
                stride: hdr.stride,
                payload_size: sh.payload_size,
                flags: sh.flags,
                generation: (sh.generation_and_epoch >> 32) as u32,
                stream_epoch: (sh.generation_and_epoch & 0xFFFF_FFFF) as u32,
            };

            let closed = hdr.state.load(Ordering::Acquire) == SHM_STATE_CLOSED;
            unpin(&self.lease);

            if closed {
                return Err(ShmV2Error::Closed);
            }
            self.last_seq = seq;
            return Ok(Some(meta));
        }

        Ok(None)
    }

    pub fn is_closed(&self) -> bool {
        let hdr = unsafe { &*(self.mmap.as_ptr() as *const ShmV2Header) };
        hdr.state.load(Ordering::Acquire) == SHM_STATE_CLOSED
    }

    pub fn wait_hint(&self, _timeout: Duration) {
        std::thread::yield_now();
    }
}
