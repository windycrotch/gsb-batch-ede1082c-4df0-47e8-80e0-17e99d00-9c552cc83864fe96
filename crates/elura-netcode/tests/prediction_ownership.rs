//! Ownership rules for the client prediction buffer when authoritative states
//! arrive: monotonic confirmed ticks, transactional replay-limit rejection, and
//! the corrected current state returned after a normal replay.

use elura_netcode::{NetcodeError, PredictionBuffer, PredictionConfig};

fn buffer() -> PredictionBuffer<i32, i32> {
    PredictionBuffer::new(PredictionConfig::default()).unwrap()
}

#[test]
fn authoritative_tick_moving_forward_advances_confirmed_tick_and_corrects_state() {
    let mut prediction = buffer();
    // Local predictions: state accumulates the input each tick.
    prediction.record(1, 1, 1).unwrap();
    prediction.record(2, 2, 3).unwrap();
    prediction.record(3, 3, 6).unwrap();
    prediction.record(4, 4, 10).unwrap();

    let report = prediction
        .reconcile(2, 3, |state, _, input| *state += input)
        .unwrap();

    assert_eq!(report.authoritative_tick, 2);
    assert_eq!(report.replayed_inputs, 2);
    assert_eq!(report.corrected_state, 10); // 3 + 3 + 4
    assert_eq!(report.current_tick, 4);
    assert_eq!(prediction.confirmed_tick(), 2);
    // Frames at or before the authoritative tick are handed over; the rest stay.
    assert_eq!(prediction.pending_len(), 2);
    assert_eq!(
        prediction
            .frames()
            .map(|frame| (frame.tick, frame.predicted_state))
            .collect::<Vec<_>>(),
        vec![(3, 6), (4, 10)]
    );

    // A later authoritative state keeps moving the confirmed tick forward.
    let next = prediction
        .reconcile(4, 10, |state, _, input| *state += input)
        .unwrap();
    assert_eq!(next.corrected_state, 10);
    assert_eq!(next.replayed_inputs, 0);
    assert_eq!(prediction.confirmed_tick(), 4);
    assert!(prediction.is_empty());
}

#[test]
fn authoritative_tick_moving_backwards_is_rejected_and_buffer_is_untouched() {
    let mut prediction = buffer();
    prediction.record(1, 1, 1).unwrap();
    prediction.record(2, 2, 3).unwrap();
    let established = prediction
        .reconcile(2, 3, |state, _, input| *state += input)
        .unwrap();
    assert_eq!(established.corrected_state, 3);
    assert_eq!(prediction.confirmed_tick(), 2);

    let snapshot: Vec<(u64, i32)> = prediction
        .frames()
        .map(|frame| (frame.tick, frame.predicted_state))
        .collect();

    // An older authoritative tick must never roll the confirmed tick backwards.
    let error = prediction
        .reconcile(1, 99, |state, _, input| *state += input)
        .unwrap_err();
    assert!(matches!(error, NetcodeError::InvalidInput(_)));

    // Nothing was consumed, mutated, or re-confirmed.
    assert_eq!(prediction.confirmed_tick(), 2);
    assert_eq!(prediction.pending_len(), 0);
    let after: Vec<(u64, i32)> = prediction
        .frames()
        .map(|frame| (frame.tick, frame.predicted_state))
        .collect();
    assert_eq!(after, snapshot);

    // Zero is backwards relative to any established confirmed tick as well.
    let mut fresh = buffer();
    fresh.record(1, 1, 1).unwrap();
    fresh
        .reconcile(1, 1, |state, _, input| *state += input)
        .unwrap();
    assert!(matches!(
        fresh.reconcile(0, 0, |state, _, input| *state += input),
        Err(NetcodeError::InvalidInput(_))
    ));
    assert_eq!(fresh.confirmed_tick(), 1);
}

#[test]
fn replay_over_limit_is_rejected_without_dropping_any_frame() {
    let mut config = PredictionConfig::default();
    config.max_replay_steps = 2;
    let mut prediction = PredictionBuffer::new(config).unwrap();
    for tick in 1..=4u64 {
        prediction.record(tick, tick as i32, tick as i32).unwrap();
    }
    let retained: Vec<(u64, i32)> = prediction
        .frames()
        .map(|frame| (frame.tick, frame.predicted_state))
        .collect();

    // Replaying all four inputs exceeds the two-step limit.
    let error = prediction
        .reconcile(0, 0, |state, _, input| *state += input)
        .unwrap_err();
    assert_eq!(error, NetcodeError::ReplayLimitExceeded);

    // The buffer, confirmed tick, and every retained frame are unchanged.
    assert_eq!(prediction.confirmed_tick(), 0);
    assert_eq!(prediction.pending_len(), 4);
    let after: Vec<(u64, i32)> = prediction
        .frames()
        .map(|frame| (frame.tick, frame.predicted_state))
        .collect();
    assert_eq!(after, retained);

    // The same buffer still accepts an in-bounds reconciliation afterwards.
    let report = prediction
        .reconcile(3, 6, |state, _, input| *state += input)
        .unwrap();
    assert_eq!(report.replayed_inputs, 1);
    assert_eq!(report.corrected_state, 10);
    assert_eq!(prediction.confirmed_tick(), 3);
    assert_eq!(prediction.pending_len(), 1);
}

#[test]
fn equal_authoritative_tick_is_idempotent_reconfirmation() {
    let mut prediction = buffer();
    prediction.record(1, 1, 1).unwrap();
    prediction.record(2, 2, 3).unwrap();

    let first = prediction
        .reconcile(1, 1, |state, _, input| *state += input)
        .unwrap();
    assert_eq!(first.corrected_state, 3);

    // The same authoritative tick is not "backwards"; replaying it again keeps
    // the confirmed tick stable and re-derives the same corrected state.
    let second = prediction
        .reconcile(1, 1, |state, _, input| *state += input)
        .unwrap();
    assert_eq!(second.authoritative_tick, 1);
    assert_eq!(second.corrected_state, 3);
    assert_eq!(prediction.confirmed_tick(), 1);
    assert_eq!(prediction.pending_len(), 1);
}
