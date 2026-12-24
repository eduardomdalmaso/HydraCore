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

_Static_assert(__atomic_always_lock_free(sizeof(uint32_t), 0),
               "uint32_t atomics must be lock-free");

#define HYDRA_OK            0
#define HYDRA_ERR_ARG      -1
#define HYDRA_ERR_OVERFLOW -2
#define HYDRA_ERR_UNDERFLOW -3
#define HYDRA_ERR_ALIGN    -4

int hydra_pin_slot(uint32_t *pin_ptr, uint32_t max_pins) {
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

int hydra_unpin_slot(uint32_t *pin_ptr) {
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

int hydra_load_u32_acq(const uint32_t *ptr, uint32_t *out) {
    if (!ptr || !out) {
        return HYDRA_ERR_ARG;
    }
    if (((uintptr_t)ptr % alignof(uint32_t)) != 0) {
        return HYDRA_ERR_ALIGN;
    }
    *out = __atomic_load_n(ptr, __ATOMIC_ACQUIRE);
    return HYDRA_OK;
}

int hydra_load_u64_acq(const uint64_t *ptr, uint64_t *out) {
    if (!ptr || !out) {
        return HYDRA_ERR_ARG;
    }
    if (((uintptr_t)ptr % alignof(uint64_t)) != 0) {
        return HYDRA_ERR_ALIGN;
    }
    *out = __atomic_load_n(ptr, __ATOMIC_ACQUIRE);
    return HYDRA_OK;
}
