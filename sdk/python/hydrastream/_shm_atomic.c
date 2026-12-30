/*
 * Minimal lock-free C11/GCC atomic helper for HydraStream Python SHM v2 Reader.
 * Uses CAS loops (__atomic_compare_exchange_n) to prevent overflow/underflow
 * from ever being visible to the Rust writer.
 *
 * Memory ordering (matching crates/hydra-engine/src/shm_v2/writer.rs):
 *   - pin_slot   : ACQUIRE on success, RELAXED on failure
 *   - unpin_slot : RELEASE on success, RELAXED on failure
 *   - load_u32/64: ACQUIRE
 */

#include <stdalign.h>
#include <stdint.h>

#ifdef _WIN32
#define HYDRA_EXPORT __declspec(dllexport)
#else
#define HYDRA_EXPORT
#endif

_Static_assert(__atomic_always_lock_free(sizeof(uint32_t), 0),
               "uint32_t atomics must be lock-free");
_Static_assert(__atomic_always_lock_free(sizeof(uint64_t), 0),
               "uint64_t atomics must be lock-free");

#define HYDRA_OK            0
#define HYDRA_ERR_ARG      -1
#define HYDRA_ERR_OVERFLOW -2
#define HYDRA_ERR_UNDERFLOW -3
#define HYDRA_ERR_ALIGN    -4

HYDRA_EXPORT int hydra_pin_slot(uint32_t *pin_ptr, uint32_t max_pins) {
    if (!pin_ptr || max_pins == 0) {
        return HYDRA_ERR_ARG;
    }
    if (((uintptr_t)pin_ptr % alignof(uint32_t)) != 0) {
        return HYDRA_ERR_ALIGN;
    }
    uint32_t cur = __atomic_load_n(pin_ptr, __ATOMIC_RELAXED);
    for (;;) {
        if (cur >= max_pins) {
            return HYDRA_ERR_OVERFLOW;
        }
        uint32_t next = cur + 1;
        if (__atomic_compare_exchange_n(
                pin_ptr, &cur, next, 0, __ATOMIC_ACQUIRE, __ATOMIC_RELAXED)) {
            return HYDRA_OK;
        }
    }
}

HYDRA_EXPORT int hydra_unpin_slot(uint32_t *pin_ptr) {
    if (!pin_ptr) {
        return HYDRA_ERR_ARG;
    }
    if (((uintptr_t)pin_ptr % alignof(uint32_t)) != 0) {
        return HYDRA_ERR_ALIGN;
    }
    uint32_t cur = __atomic_load_n(pin_ptr, __ATOMIC_RELAXED);
    for (;;) {
        if (cur == 0) {
            return HYDRA_ERR_UNDERFLOW;
        }
        uint32_t next = cur - 1;
        if (__atomic_compare_exchange_n(
                pin_ptr, &cur, next, 0, __ATOMIC_RELEASE, __ATOMIC_RELAXED)) {
            return HYDRA_OK;
        }
    }
}

HYDRA_EXPORT int hydra_load_u32_acq(const uint32_t *ptr, uint32_t *out) {
    if (!ptr || !out) {
        return HYDRA_ERR_ARG;
    }
    if (((uintptr_t)ptr % alignof(uint32_t)) != 0) {
        return HYDRA_ERR_ALIGN;
    }
    *out = __atomic_load_n(ptr, __ATOMIC_ACQUIRE);
    return HYDRA_OK;
}

HYDRA_EXPORT int hydra_load_u64_acq(const uint64_t *ptr, uint64_t *out) {
    if (!ptr || !out) {
        return HYDRA_ERR_ARG;
    }
    if (((uintptr_t)ptr % alignof(uint64_t)) != 0) {
        return HYDRA_ERR_ALIGN;
    }
    *out = __atomic_load_n(ptr, __ATOMIC_ACQUIRE);
    return HYDRA_OK;
}

HYDRA_EXPORT int hydra_load_u32_seq_cst(const uint32_t *ptr, uint32_t *out) {
    if (!ptr || !out) {
        return HYDRA_ERR_ARG;
    }
    if (((uintptr_t)ptr % alignof(uint32_t)) != 0) {
        return HYDRA_ERR_ALIGN;
    }
    *out = __atomic_load_n(ptr, __ATOMIC_SEQ_CST);
    return HYDRA_OK;
}

HYDRA_EXPORT int hydra_store_u32_rel(uint32_t *ptr, uint32_t val) {
    if (!ptr) {
        return HYDRA_ERR_ARG;
    }
    if (((uintptr_t)ptr % alignof(uint32_t)) != 0) {
        return HYDRA_ERR_ALIGN;
    }
    __atomic_store_n(ptr, val, __ATOMIC_RELEASE);
    return HYDRA_OK;
}

HYDRA_EXPORT int hydra_store_u64_rel(uint64_t *ptr, uint64_t val) {
    if (!ptr) {
        return HYDRA_ERR_ARG;
    }
    if (((uintptr_t)ptr % alignof(uint64_t)) != 0) {
        return HYDRA_ERR_ALIGN;
    }
    __atomic_store_n(ptr, val, __ATOMIC_RELEASE);
    return HYDRA_OK;
}

/* Dekker/Store-Buffering safe: SEQ_CST fetch_or pairs with SEQ_CST slot_state load. */
HYDRA_EXPORT int hydra_lease_pin_bit(uint64_t *mask_ptr, uint32_t slot_idx) {
    if (!mask_ptr || slot_idx >= 64) {
        return HYDRA_ERR_ARG;
    }
    if (((uintptr_t)mask_ptr % alignof(uint64_t)) != 0) {
        return HYDRA_ERR_ALIGN;
    }
    uint64_t bit = ((uint64_t)1) << slot_idx;
    __atomic_fetch_or(mask_ptr, bit, __ATOMIC_SEQ_CST);
    return HYDRA_OK;
}

HYDRA_EXPORT int hydra_lease_unpin_bit(uint64_t *mask_ptr, uint32_t slot_idx) {
    if (!mask_ptr || slot_idx >= 64) {
        return HYDRA_ERR_ARG;
    }
    if (((uintptr_t)mask_ptr % alignof(uint64_t)) != 0) {
        return HYDRA_ERR_ALIGN;
    }
    uint64_t bit = ((uint64_t)1) << slot_idx;
    __atomic_fetch_and(mask_ptr, ~bit, __ATOMIC_RELEASE);
    return HYDRA_OK;
}
