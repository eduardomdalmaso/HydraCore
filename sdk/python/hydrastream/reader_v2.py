"""
HydraStream Python SDK — SHM v2 Reader (flock-backed Lease Pin/Refcount protocol).

Respects the exact binary layout of:
- `crates/hydra-engine/src/shm_v2/mod.rs` (64B global header, 64B slot header)
- `crates/hydra-engine/src/shm_v2/lease.rs` (64 x 64B cache-line-aligned lease entries)

Memory ordering (Dekker / Store-Buffering safe):
- pin_slot   : `__ATOMIC_SEQ_CST` (`hydra_lease_pin_bit`) followed by `__ATOMIC_SEQ_CST` load of `slot_state`
- unpin_slot : `__ATOMIC_RELEASE` (`hydra_lease_unpin_bit`)

Fork safety:
- Lease lock FD is opened non-inheritable (`O_CLOEXEC`) AND registered with
  `os.register_at_fork(after_in_child=...)` so forked children close their inherited FD
  immediately without keeping a dead parent's flock alive.
"""

from __future__ import annotations

import os
import ctypes
if os.name == "nt":
    import msvcrt
    from ctypes import wintypes

    _kernel32 = ctypes.windll.kernel32
    _LOCKFILE_FAIL_IMMEDIATELY = 0x00000001
    _LOCKFILE_EXCLUSIVE_LOCK = 0x00000002

    class _OVERLAPPED(ctypes.Structure):
        _fields_ = [
            ("Internal", ctypes.c_size_t),
            ("InternalHigh", ctypes.c_size_t),
            ("Offset", wintypes.DWORD),
            ("OffsetHigh", wintypes.DWORD),
            ("hEvent", wintypes.HANDLE),
        ]

    def _try_lock_exclusive(fd: int) -> bool:
        handle = msvcrt.get_osfhandle(fd)
        ov = _OVERLAPPED()
        rc = _kernel32.LockFileEx(
            wintypes.HANDLE(handle),
            _LOCKFILE_EXCLUSIVE_LOCK | _LOCKFILE_FAIL_IMMEDIATELY,
            0,
            1,
            0,
            ctypes.byref(ov),
        )
        return bool(rc)

    def _unlock_fd(fd: int) -> None:
        handle = msvcrt.get_osfhandle(fd)
        ov = _OVERLAPPED()
        _kernel32.UnlockFileEx(wintypes.HANDLE(handle), 0, 1, 0, ctypes.byref(ov))
else:
    import fcntl

    def _try_lock_exclusive(fd: int) -> bool:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            return True
        except BlockingIOError:
            return False

    def _unlock_fd(fd: int) -> None:
        fcntl.flock(fd, fcntl.LOCK_UN)

import mmap
import struct
import tempfile
import time
import weakref
from dataclasses import dataclass
from typing import Generator, Optional, Tuple

_LIB_NAME = "_shm_atomic.dll" if os.name == "nt" else "_shm_atomic.so"
_ATOMIC_SO_PATH = os.path.join(os.path.dirname(os.path.abspath(__file__)), _LIB_NAME)
_MAX_PINS = 1024
_HYDRA_OK = 0

MAX_LEASE_READERS = 64
LEASE_ENTRY_SIZE = 64
LEASE_FREE = 0
LEASE_ACTIVE = 1

HYDRA_MAGIC = 0x48594452  # "HYDR"
HYDRA_SHM_V2_VERSION = 2

SHM_STATE_OPEN = 0
SHM_STATE_CLOSING = 1
SHM_STATE_CLOSED = 2

SLOT_FREE = 0
SLOT_WRITING = 1
SLOT_READY = 2

FLAG_DISCONTINUITY = 1 << 0
FLAG_KEYFRAME = 1 << 1

GLOBAL_HEADER_SIZE = 64
SLOT_HEADER_SIZE = 64

_GLOBAL_FMT = "<IIIIIIIIQIIQII"  # 64 bytes exact
_SLOT_FMT = "<QIIqqIIQIIQ"       # 64 bytes exact


def _load_atomic_lib() -> ctypes.CDLL:
    if not os.path.exists(_ATOMIC_SO_PATH):
        build_cmd = (
            "gcc -O3 -Wall -Wextra -Werror -shared "
            "sdk/python/hydrastream/_shm_atomic.c -o sdk/python/hydrastream/_shm_atomic.dll"
            if os.name == "nt"
            else "gcc -O3 -Wall -Wextra -Werror -shared -fPIC "
            "sdk/python/hydrastream/_shm_atomic.c -o sdk/python/hydrastream/_shm_atomic.so"
        )
        raise RuntimeError(
            f"Required atomic helper not found at {_ATOMIC_SO_PATH}. "
            f"Build it with: {build_cmd}"
        )
    lib = ctypes.CDLL(_ATOMIC_SO_PATH)
    lib.hydra_pin_slot.argtypes = [ctypes.c_void_p, ctypes.c_uint32]
    lib.hydra_pin_slot.restype = ctypes.c_int
    lib.hydra_unpin_slot.argtypes = [ctypes.c_void_p]
    lib.hydra_unpin_slot.restype = ctypes.c_int
    lib.hydra_load_u32_acq.argtypes = [ctypes.c_void_p, ctypes.POINTER(ctypes.c_uint32)]
    lib.hydra_load_u32_acq.restype = ctypes.c_int
    lib.hydra_load_u64_acq.argtypes = [ctypes.c_void_p, ctypes.POINTER(ctypes.c_uint64)]
    lib.hydra_load_u64_acq.restype = ctypes.c_int
    lib.hydra_load_u32_seq_cst.argtypes = [ctypes.c_void_p, ctypes.POINTER(ctypes.c_uint32)]
    lib.hydra_load_u32_seq_cst.restype = ctypes.c_int
    lib.hydra_store_u32_rel.argtypes = [ctypes.c_void_p, ctypes.c_uint32]
    lib.hydra_store_u32_rel.restype = ctypes.c_int
    lib.hydra_store_u64_rel.argtypes = [ctypes.c_void_p, ctypes.c_uint64]
    lib.hydra_store_u64_rel.restype = ctypes.c_int
    lib.hydra_lease_pin_bit.argtypes = [ctypes.c_void_p, ctypes.c_uint32]
    lib.hydra_lease_pin_bit.restype = ctypes.c_int
    lib.hydra_lease_unpin_bit.argtypes = [ctypes.c_void_p, ctypes.c_uint32]
    lib.hydra_lease_unpin_bit.restype = ctypes.c_int
    return lib


_ATOMIC_LIB = _load_atomic_lib()
_LIVE_LEASE_FDS: list = []


def _close_inherited_lease_fds() -> None:
    for ref in list(_LIVE_LEASE_FDS):
        reader = ref()
        if reader is not None:
            reader._drop_lock_fd_in_child()
    _LIVE_LEASE_FDS.clear()


if hasattr(os, "register_at_fork"):
    os.register_at_fork(after_in_child=_close_inherited_lease_fds)


class ShmV2ClosedError(RuntimeError):
    """Raised when the SHM v2 ring buffer transitions to CLOSED."""


class ShmV2GenerationChanged(RuntimeError):
    """Raised when a reader detects a pipeline generation rollover."""


@dataclass
class FrameV2Meta:
    seq: int
    pts: int
    dts: int
    tb_num: int
    tb_den: int
    timestamp_us: int
    width: int
    height: int
    format_id: int
    stride: int
    payload_size: int
    flags: int
    generation: int
    stream_epoch: int


@dataclass
class ReaderMetrics:
    frames_received: int = 0
    frames_dropped: int = 0
    pin_retries: int = 0
    last_read_latency_ms: float = 0.0
    discontinuities: int = 0


class ShmV2Reader:
    """Backend-agnostic Python reader for HydraFrame SHM v2 using flock-backed lease pins."""

    def __init__(
        self,
        shm_key: str,
        path: Optional[str] = None,
        allow_legacy_unleased: bool = False,
    ):
        self.shm_key = shm_key
        if path is not None:
            self.shm_path = path
        else:
            candidate = f"/dev/shm/hydra_v2_{shm_key}"
            if os.path.exists(candidate):
                self.shm_path = candidate
            else:
                self.shm_path = os.path.join(tempfile.gettempdir(), f"hydra_v2_{shm_key}")

        self._file = open(self.shm_path, "r+b")
        self._mmap = mmap.mmap(self._file.fileno(), 0, access=mmap.ACCESS_WRITE)

        (
            magic,
            version,
            self.width,
            self.height,
            self.format_id,
            self.stride,
            self.slot_count,
            self.slot_size,
            _write_seq,
            _notify_seq,
            _state,
            _epoch,
            self.generation,
            _latest_slot,
        ) = struct.unpack_from(_GLOBAL_FMT, self._mmap, 0)

        if magic != HYDRA_MAGIC or version != HYDRA_SHM_V2_VERSION:
            self.close()
            raise ValueError(f"Invalid SHM v2 header: magic={hex(magic)} version={version}")

        self._base_ref = ctypes.c_char.from_buffer(self._mmap)
        self._base_addr = ctypes.addressof(self._base_ref)
        self._mmap_len = len(self._mmap)

        self._lease_file = None
        self._lease_mmap = None
        self._lease_base_ref = None
        self._lease_base_addr = 0
        self._lease_lock_fd: Optional[int] = None
        self._lease_idx: Optional[int] = None

        lease_path = f"{self.shm_path}.leases"
        if os.path.exists(lease_path):
            self._acquire_lease(lease_path)
        elif not allow_legacy_unleased:
            self.close()
            raise RuntimeError(
                f"SHM v2 lease table missing at {lease_path} "
                "(pass allow_legacy_unleased=True only for legacy tests)."
            )

        self.last_seq = 0
        self.metrics = ReaderMetrics()

    def _acquire_lease(self, lease_path: str) -> None:
        for idx in range(MAX_LEASE_READERS):
            lock_path = f"{self.shm_path}.l{idx}"
            fd = os.open(lock_path, os.O_CREAT | os.O_RDWR)
            os.set_inheritable(fd, False)
            if not _try_lock_exclusive(fd):
                os.close(fd)
                continue

            # Lock granted by kernel: any previous owner is provably dead.
            self._lease_lock_fd = fd
            self._lease_idx = idx
            self._lease_file = open(lease_path, "r+b")
            self._lease_mmap = mmap.mmap(self._lease_file.fileno(), 0, access=mmap.ACCESS_WRITE)
            self._lease_base_ref = ctypes.c_char.from_buffer(self._lease_mmap)
            self._lease_base_addr = ctypes.addressof(self._lease_base_ref)

            entry_addr = self._lease_base_addr + idx * LEASE_ENTRY_SIZE
            _ATOMIC_LIB.hydra_store_u64_rel(entry_addr + 8, 0)
            _ATOMIC_LIB.hydra_store_u32_rel(entry_addr + 4, self.generation)
            _ATOMIC_LIB.hydra_store_u32_rel(entry_addr + 0, LEASE_ACTIVE)
            _LIVE_LEASE_FDS.append(weakref.ref(self))
            return

        self.close()
        raise RuntimeError(f"SHM v2 lease table full ({MAX_LEASE_READERS} live readers)")

    def _drop_lock_fd_in_child(self) -> None:
        fd = self._lease_lock_fd
        self._lease_lock_fd = None
        if fd is not None:
            try:
                os.close(fd)
            except OSError:
                pass

    def _pin_slot(self, idx: int, pin_offset: int) -> None:
        if self._lease_idx is not None:
            mask_addr = self._lease_base_addr + self._lease_idx * LEASE_ENTRY_SIZE + 8
            rc = _ATOMIC_LIB.hydra_lease_pin_bit(mask_addr, idx)
            if rc != _HYDRA_OK:
                raise RuntimeError(f"hydra_lease_pin_bit failed (rc={rc}) for slot {idx}")
            return
        if pin_offset < 0 or pin_offset + 4 > self._mmap_len:
            raise ValueError(f"pin_offset out of bounds: {pin_offset}")
        rc = _ATOMIC_LIB.hydra_pin_slot(self._base_addr + pin_offset, _MAX_PINS)
        if rc != _HYDRA_OK:
            raise RuntimeError(f"hydra_pin_slot failed (rc={rc}) at offset {pin_offset}")

    def _unpin_slot(self, idx: int, pin_offset: int) -> None:
        if self._lease_idx is not None:
            mask_addr = self._lease_base_addr + self._lease_idx * LEASE_ENTRY_SIZE + 8
            rc = _ATOMIC_LIB.hydra_lease_unpin_bit(mask_addr, idx)
            if rc != _HYDRA_OK:
                raise RuntimeError(f"hydra_lease_unpin_bit failed (rc={rc}) for slot {idx}")
            return
        if pin_offset < 0 or pin_offset + 4 > self._mmap_len:
            raise ValueError(f"pin_offset out of bounds: {pin_offset}")
        rc = _ATOMIC_LIB.hydra_unpin_slot(self._base_addr + pin_offset)
        if rc != _HYDRA_OK:
            raise RuntimeError(f"hydra_unpin_slot failed (rc={rc}) at offset {pin_offset}")

    def _load_u32_acq(self, offset: int) -> int:
        val = ctypes.c_uint32(0)
        rc = _ATOMIC_LIB.hydra_load_u32_acq(self._base_addr + offset, ctypes.byref(val))
        if rc != _HYDRA_OK:
            raise RuntimeError(f"hydra_load_u32_acq failed (rc={rc}) at offset {offset}")
        return val.value

    def _load_u32_seq_cst(self, offset: int) -> int:
        val = ctypes.c_uint32(0)
        rc = _ATOMIC_LIB.hydra_load_u32_seq_cst(self._base_addr + offset, ctypes.byref(val))
        if rc != _HYDRA_OK:
            raise RuntimeError(f"hydra_load_u32_seq_cst failed (rc={rc}) at offset {offset}")
        return val.value

    def read_latest(self) -> Optional[Tuple[FrameV2Meta, bytes]]:
        """Reads the latest READY frame safely under a lease pin, returning (meta, bytes) or None."""
        t0 = time.perf_counter()
        state = self._load_u32_acq(44)
        if state == SHM_STATE_CLOSED:
            raise ShmV2ClosedError(f"SHM v2 '{self.shm_key}' is closed")

        cur_gen = self._load_u32_acq(56)
        if cur_gen != self.generation:
            raise ShmV2GenerationChanged(f"generation changed {self.generation} -> {cur_gen}")

        write_seq = struct.unpack_from("<Q", self._mmap, 32)[0]
        if write_seq == 0 or write_seq <= self.last_seq:
            return None

        if self.last_seq > 0 and (write_seq - self.last_seq) > self.slot_count:
            self.metrics.frames_dropped += (write_seq - self.last_seq) - self.slot_count

        for _ in range(3):
            idx = struct.unpack_from("<I", self._mmap, 60)[0]
            if idx >= self.slot_count:
                self.metrics.pin_retries += 1
                continue
            slot_off = GLOBAL_HEADER_SIZE + idx * self.slot_size
            pin_off = slot_off + 8
            self._pin_slot(idx, pin_off)
            try:
                # Dekker / Store-Buffering handshake: read slot_state with SEQ_CST after pin.
                slot_state = self._load_u32_seq_cst(slot_off + 12)
                if slot_state != SLOT_READY:
                    self.metrics.pin_retries += 1
                    continue

                (
                    slot_seq,
                    _pin_count,
                    _slot_state,
                    pts,
                    dts,
                    tb_num,
                    tb_den,
                    timestamp_us,
                    payload_size,
                    flags,
                    gen_and_epoch,
                ) = struct.unpack_from(_SLOT_FMT, self._mmap, slot_off)

                if slot_seq == 0 or slot_seq <= self.last_seq:
                    self.metrics.pin_retries += 1
                    continue
                if payload_size > (self.slot_size - SLOT_HEADER_SIZE):
                    raise ValueError(f"Invalid payload_size {payload_size} > slot capacity")

                start = slot_off + SLOT_HEADER_SIZE
                data = bytes(self._mmap[start : start + payload_size])

                if self._load_u32_acq(44) == SHM_STATE_CLOSED:
                    raise ShmV2ClosedError(f"SHM v2 '{self.shm_key}' closed during read")

                slot_gen = (gen_and_epoch >> 32) & 0xFFFFFFFF
                slot_epoch = gen_and_epoch & 0xFFFFFFFF
                if slot_gen != self.generation:
                    raise ShmV2GenerationChanged(f"slot generation {slot_gen} != {self.generation}")

                self.last_seq = slot_seq
                self.metrics.frames_received += 1
                if flags & FLAG_DISCONTINUITY:
                    self.metrics.discontinuities += 1
                self.metrics.last_read_latency_ms = (time.perf_counter() - t0) * 1000.0

                return (
                    FrameV2Meta(
                        seq=slot_seq,
                        pts=pts,
                        dts=dts,
                        tb_num=tb_num,
                        tb_den=tb_den,
                        timestamp_us=timestamp_us,
                        width=self.width,
                        height=self.height,
                        format_id=self.format_id,
                        stride=self.stride,
                        payload_size=payload_size,
                        flags=flags,
                        generation=slot_gen,
                        stream_epoch=slot_epoch,
                    ),
                    data,
                )
            finally:
                self._unpin_slot(idx, pin_off)

        return None

    def stream(self, target_fps: float = 30.0) -> Generator[Tuple[FrameV2Meta, bytes], None, None]:
        """Yields frames throttled to an independent consumer target_fps."""
        min_interval = 1.0 / max(target_fps, 0.1)
        last_yield = 0.0
        while True:
            now = time.monotonic()
            if now - last_yield >= min_interval:
                res = self.read_latest()
                if res is not None:
                    last_yield = now
                    yield res
            time.sleep(0.001)

    def close(self) -> None:
        if getattr(self, "_lease_idx", None) is not None and getattr(self, "_lease_base_addr", 0):
            entry_addr = self._lease_base_addr + self._lease_idx * LEASE_ENTRY_SIZE
            _ATOMIC_LIB.hydra_store_u64_rel(entry_addr + 8, 0)
            _ATOMIC_LIB.hydra_store_u32_rel(entry_addr + 0, LEASE_FREE)
        self._lease_idx = None
        if getattr(self, "_lease_base_ref", None) is not None:
            self._lease_base_ref = None
        self._lease_base_addr = 0
        if getattr(self, "_lease_mmap", None):
            self._lease_mmap.close()
            self._lease_mmap = None
        if getattr(self, "_lease_file", None):
            self._lease_file.close()
            self._lease_file = None
        if getattr(self, "_lease_lock_fd", None) is not None:
            try:
                _unlock_fd(self._lease_lock_fd)
                os.close(self._lease_lock_fd)
            except OSError:
                pass
            self._lease_lock_fd = None

        if getattr(self, "_base_ref", None) is not None:
            self._base_ref = None
        if getattr(self, "_mmap", None):
            self._mmap.close()
            self._mmap = None
        if getattr(self, "_file", None):
            self._file.close()
            self._file = None

    def __enter__(self) -> "ShmV2Reader":
        return self

    def __exit__(self, *_args) -> None:
        self.close()
