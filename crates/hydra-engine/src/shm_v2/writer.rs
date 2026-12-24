//! SHM v2 Writer with non-blocking slot claim respecting active reader pins.

use std::fs::{File, OpenOptions};
use std::path::PathBuf;
use std::sync::atomic::{AtomicU32, AtomicU64, Ordering};

use memmap2::{MmapMut, MmapOptions};

use crate::media::types::{PixelFormat, Timebase};
use crate::shm::{futex_wake_shared, HYDRA_MAGIC};
use crate::shm_v2::lease::LeaseTable;
use crate::shm_v2::{
    align_up_64, shm_v2_path, ShmV2Error, ShmV2Header, ShmV2SlotHeader, DEFAULT_V2_SLOTS,
    FRAME_FLAG_DISCONTINUITY, HYDRA_SHM_V2_VERSION, SHM_STATE_CLOSED, SHM_STATE_CLOSING,
    SHM_STATE_OPEN, SLOT_FREE, SLOT_READY, SLOT_WRITING,
};

pub struct ShmV2Writer {
    pub key: String,
    pub path: PathBuf,
    mmap: MmapMut,
    slot_count: usize,
    slot_size: usize,
    max_payload: usize,
    next_cursor: usize,
    next_seq: u64,
    generation: u32,
    pending_discontinuity: bool,
    writer_dropped_frames: AtomicU64,
    leases_reclaimed: AtomicU64,
    lease_table: LeaseTable,
    _file: File,
}

unsafe impl Send for ShmV2Writer {}

impl ShmV2Writer {
    pub fn create(
        key: &str,
        width: u32,
        height: u32,
        format: PixelFormat,
        slot_count: usize,
        generation: u32,
    ) -> Result<Self, ShmV2Error> {
        let slots = if slot_count == 0 { DEFAULT_V2_SLOTS } else { slot_count };
        let (stride, frame_bytes) = format.bytes_for_dimensions(width, height);
        let max_payload = frame_bytes.max(64);
        let slot_size = align_up_64(64 + max_payload);
        let total_size = 64 + slots * slot_size;

        let path = shm_v2_path(key);
        let file = OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&path)?;
        file.set_len(total_size as u64)?;
        let mut mmap = unsafe { MmapOptions::new().map_mut(&file)? };

        let hdr = unsafe { &mut *(mmap.as_mut_ptr() as *mut ShmV2Header) };
        hdr.magic = HYDRA_MAGIC;
        hdr.version = HYDRA_SHM_V2_VERSION;
        hdr.width = width;
        hdr.height = height;
        hdr.format_id = format.format_id();
        hdr.stride = stride;
        hdr.slot_count = slots as u32;
        hdr.slot_size = slot_size as u32;
        hdr.write_seq = AtomicU64::new(0);
        hdr.notify_seq = AtomicU32::new(0);
        hdr.state = AtomicU32::new(SHM_STATE_OPEN);
        hdr.stream_epoch = AtomicU64::new(1);
        hdr.generation = generation;
        hdr.latest_slot = AtomicU32::new(0);

        for i in 0..slots {
            let off = 64 + i * slot_size;
            let sh = unsafe { &mut *(mmap.as_mut_ptr().add(off) as *mut ShmV2SlotHeader) };
            sh.slot_seq = AtomicU64::new(0);
            sh.pin_count = AtomicU32::new(0);
            sh.slot_state = AtomicU32::new(SLOT_FREE);
        }

        let lease_table = LeaseTable::create(&path, generation)?;

        Ok(Self {
            key: key.to_string(),
            path,
            mmap,
            slot_count: slots,
            slot_size,
            max_payload,
            next_cursor: 0,
            next_seq: 0,
            generation,
            pending_discontinuity: false,
            writer_dropped_frames: AtomicU64::new(0),
            leases_reclaimed: AtomicU64::new(0),
            lease_table,
            _file: file,
        })
    }

    pub fn writer_dropped_frames(&self) -> u64 {
        self.writer_dropped_frames.load(Ordering::Relaxed)
    }

    pub fn leases_reclaimed(&self) -> u64 {
        self.leases_reclaimed.load(Ordering::Relaxed)
    }

    pub fn generation(&self) -> u32 {
        self.generation
    }

    /// Writes a frame into the first unpinned slot without blocking.
    /// Returns `Ok(Some(seq))` on publish, or `Ok(None)` if all slots are pinned (frame dropped).
    pub fn write_frame(
        &mut self,
        pts: i64,
        dts: i64,
        timebase: Timebase,
        timestamp_us: u64,
        stream_epoch: u64,
        mut flags: u32,
        payload: &[u8],
    ) -> Result<Option<u64>, ShmV2Error> {
        if payload.len() > self.max_payload {
            return Err(ShmV2Error::PayloadTooLarge {
                size: payload.len(),
                max: self.max_payload,
            });
        }

        let idx = match self.try_claim_slot() {
            Some(i) => i,
            None => {
                self.writer_dropped_frames.fetch_add(1, Ordering::Relaxed);
                self.pending_discontinuity = true;
                return Ok(None);
            }
        };

        if self.pending_discontinuity {
            flags |= FRAME_FLAG_DISCONTINUITY;
            self.pending_discontinuity = false;
        }

        self.next_seq += 1;
        let seq = self.next_seq;
        let slot_off = 64 + idx * self.slot_size;

        unsafe {
            let sh = &mut *(self.mmap.as_mut_ptr().add(slot_off) as *mut ShmV2SlotHeader);
            sh.pts = pts;
            sh.dts = dts;
            sh.tb_num = timebase.num;
            sh.tb_den = timebase.den;
            sh.timestamp_us = timestamp_us;
            sh.payload_size = payload.len() as u32;
            sh.flags = flags;
            sh.generation_and_epoch = ((self.generation as u64) << 32) | (stream_epoch & 0xFFFF_FFFF);

            let dst = self.mmap.as_mut_ptr().add(slot_off + 64);
            std::ptr::copy_nonoverlapping(payload.as_ptr(), dst, payload.len());

            sh.slot_seq.store(seq, Ordering::Release);
            sh.slot_state.store(SLOT_READY, Ordering::Release);

            let hdr = &*(self.mmap.as_ptr() as *const ShmV2Header);
            hdr.stream_epoch.store(stream_epoch, Ordering::Release);
            hdr.latest_slot.store(idx as u32, Ordering::Release);
            hdr.write_seq.store(seq, Ordering::Release);
            hdr.notify_seq.fetch_add(1, Ordering::Release);
            futex_wake_shared(&hdr.notify_seq, i32::MAX);
        }

        self.next_cursor = (idx + 1) % self.slot_count;
        Ok(Some(seq))
    }

    fn try_claim_slot(&mut self) -> Option<usize> {
        for offset in 0..self.slot_count {
            let idx = (self.next_cursor + offset) % self.slot_count;
            let slot_off = 64 + idx * self.slot_size;
            let sh = unsafe { &*(self.mmap.as_ptr().add(slot_off) as *const ShmV2SlotHeader) };

            if sh.pin_count.load(Ordering::Acquire) != 0 {
                continue;
            }
            if self.lease_table.is_slot_pinned_seq_cst(idx) {
                let rec = self.lease_table.reclaim_dead_for_slot(idx);
                if rec > 0 {
                    self.leases_reclaimed.fetch_add(rec, Ordering::Relaxed);
                }
                if self.lease_table.is_slot_pinned_seq_cst(idx) {
                    continue;
                }
            }
            let cur = sh.slot_state.load(Ordering::Acquire);
            if cur == SLOT_WRITING {
                continue;
            }
            // Dekker / Store-Buffering handshake: SeqCst CAS paired with SeqCst read of pinned_mask
            // (and SeqCst pin_slot + SeqCst slot_state load on the reader side).
            if sh
                .slot_state
                .compare_exchange(cur, SLOT_WRITING, Ordering::SeqCst, Ordering::Acquire)
                .is_err()
            {
                continue;
            }
            if sh.pin_count.load(Ordering::SeqCst) != 0
                || self.lease_table.is_slot_pinned_seq_cst(idx)
            {
                sh.slot_state.store(cur, Ordering::Release);
                continue;
            }
            return Some(idx);
        }
        None
    }

    /// Graceful OPEN -> CLOSING -> CLOSED shutdown + POSIX unlink.
    pub fn close_and_unlink(&self) {
        let hdr = unsafe { &*(self.mmap.as_ptr() as *const ShmV2Header) };
        hdr.state.store(SHM_STATE_CLOSING, Ordering::Release);
        hdr.state.store(SHM_STATE_CLOSED, Ordering::Release);
        hdr.notify_seq.fetch_add(1, Ordering::Release);
        unsafe { futex_wake_shared(&hdr.notify_seq, i32::MAX) };
        let _ = std::fs::remove_file(&self.path);
        self.lease_table.remove_files();
    }
}

impl Drop for ShmV2Writer {
    fn drop(&mut self) {
        self.close_and_unlink();
    }
}
