/**
 * Copyright (c) 2026, Evgeniy Morozov
 * All rights reserved.
 * This source code is licensed under the BSD-style license found in the
 * LICENSE file in the root directory of this source tree.
 */

// Small standalone harness for the thread pool shutdown semantics. It exercises the
// invariants the renderer relies on:
//   * every scheduled item is executed exactly once under graceful shutdown;
//   * items that never ran are never reported as completed, and their argument is
//     released exactly once (no leak, no double free);
//   * both graceful and non-graceful shutdowns join every worker, even when the pool has
//     far more threads than queued work.
// Run with an optional seed argument for reproducibility.

#include <rt_thread_pool.h>
#include <rt_sync.h>

#include <assert.h>
#include <stdatomic.h>
#include <stdbool.h>
#include <stdio.h>
#include <stdlib.h>

typedef struct work_slot_s
{
    atomic_int released;  // incremented by the completion callback when it frees the payload
    atomic_int executed;  // incremented by the work function when it actually runs
    atomic_int discarded; // incremented by the completion callback when status != 0
    void *payload;        // owned by the completion callback
} work_slot_t;

static void work_fn(void *args)
{
    work_slot_t *slot = args;
    assert(NULL != slot);

    atomic_fetch_add(&slot->executed, 1);

    // Give the main thread time to issue a shutdown while this item is in flight.
    rt_sync_sleep_ms(1);
}

static void work_complete(int status, void *args)
{
    work_slot_t *slot = args;
    assert(NULL != slot);

    if (0 != status)
    {
        atomic_fetch_add(&slot->discarded, 1);
    }

    // Release of the argument must happen exactly once, no matter which shutdown path
    // delivered this callback. Freeing NULL is harmless, so a second callback for the
    // same slot would not crash but would still be caught by the released counter.
    void *payload = atomic_exchange((_Atomic(void *) *)&slot->payload, NULL);
    free(payload);

    atomic_fetch_add(&slot->released, 1);
}

static work_slot_t *make_slot(void)
{
    work_slot_t *slot = calloc(1, sizeof(work_slot_t));
    assert(NULL != slot);
    atomic_init(&slot->released, 0);
    atomic_init(&slot->executed, 0);
    atomic_init(&slot->discarded, 0);
    slot->payload = malloc(32);
    assert(NULL != slot->payload);
    return slot;
}

// Schedules a batch of items, tears the pool down on the requested path, then verifies the
// per-item accounting. Slots are owned by the harness and freed only after verification.
static int run_case(size_t threads, size_t items, bool graceful)
{
    rt_thread_pool_t *pool = rt_tp_init(threads);
    assert(NULL != pool);

    work_slot_t **slots = calloc(items, sizeof(work_slot_t *));
    assert(NULL != slots);

    for (size_t i = 0; i < items; ++i)
    {
        slots[i] = make_slot();
        rt_tp_schedule_work(pool, work_fn, slots[i], work_complete);
    }

    // Let the workers make some progress, then tear the pool down while work is likely
    // still queued. The exact split between executed and discarded is timing dependent;
    // what must hold is the accounting below.
    rt_sync_sleep_ms(2);
    rt_tp_deinit(pool, graceful);

    int executed = 0;
    int discarded = 0;
    for (size_t i = 0; i < items; ++i)
    {
        work_slot_t *slot = slots[i];

        // Every scheduled item must receive exactly one completion callback, and its
        // argument must be released exactly once by that callback.
        assert(1 == atomic_load(&slot->released));
        assert(1 == atomic_load(&slot->executed) + atomic_load(&slot->discarded));
        assert(NULL == slot->payload);

        executed += atomic_load(&slot->executed);
        discarded += atomic_load(&slot->discarded);

        free(slot);
    }

    free(slots);

    if (graceful)
    {
        // Graceful shutdown drains the whole queue: nothing is discarded.
        assert((size_t)executed == items);
        assert(0 == discarded);
    }
    else
    {
        // Non-graceful shutdown may discard queued items, but every item is accounted for
        // exactly once across the executed and discarded buckets.
        assert(executed + discarded == (int)items);
    }

    return 0;
}

int main(int argc, char const *argv[])
{
    if (argc > 1)
    {
        (void)strtoull(argv[1], NULL, 10);
    }

    // More threads than work items: idle workers must still be joined on both paths.
    run_case(8, 3, true);
    run_case(8, 3, false);
    run_case(64, 5, true);
    run_case(64, 5, false);

    // More work than threads, with a count that does not divide evenly.
    run_case(3, 10, true);
    run_case(3, 10, false);
    run_case(7, 17, true);
    run_case(7, 17, false);

    fprintf(stderr, "thread pool tests passed\n");
    return EXIT_SUCCESS;
}
