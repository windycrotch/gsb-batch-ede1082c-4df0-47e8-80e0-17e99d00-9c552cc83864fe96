//! Rollback and authoritative-confirmation semantics for [`Room`].
//!
//! The tests drive a hand-written deterministic simulation: every command adds
//! its payload and every tick adds one, so a state reached through rollback can
//! be compared against the same commands submitted in their canonical order.

use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};

use async_trait::async_trait;
use elura_core::realtime::{
    AuthoritativeSimulation, Command, Room, RoomConfig, RoomObserver, Snapshot, SnapshotPublisher,
    Tick,
};
use elura_core::state_hash::StateHash;
use elura_core::{Error, Result};

#[derive(Clone, serde::Serialize, serde::Deserialize)]
struct Add(i64);

#[derive(Clone, Debug, PartialEq, Eq)]
struct State {
    i: i64,
}

/// Deterministic mock simulation. `fail_restore` lets a test force a rollback
/// failure after the room has already advanced.
struct Sim {
    state: State,
    fail_restore: Arc<AtomicBool>,
    /// When set, `step` fails this many times starting from the next call.
    fail_next_steps: Arc<std::sync::atomic::AtomicU64>,
}

impl Sim {
    fn new(value: i64) -> Self {
        Self {
            state: State { i: value },
            fail_restore: Arc::new(AtomicBool::new(false)),
            fail_next_steps: Arc::new(std::sync::atomic::AtomicU64::new(0)),
        }
    }
}

fn player(user_id: i64) -> elura_core::session::PlayerKey {
    elura_core::session::PlayerKey::new(1, 1, user_id).unwrap()
}

fn command(player_id: i64, sequence: u64, value: i64) -> Command<Add> {
    Command {
        player: player(player_id),
        sequence,
        value: Add(value),
    }
}

fn head_state(room: &Room<Sim>) -> i64 {
    room.subscribe_snapshots().borrow().as_ref().unwrap().i
}

#[async_trait]
impl AuthoritativeSimulation for Sim {
    type Command = Add;
    type Snapshot = State;

    async fn apply(&mut self, c: Command<Add>) -> Result<()> {
        self.state.i += c.value.0;
        Ok(())
    }

    async fn step(&mut self, _: Tick) -> Result<()> {
        let remaining = self.fail_next_steps.load(Ordering::Acquire);
        if remaining > 0 {
            self.fail_next_steps.store(remaining - 1, Ordering::Release);
            return Err(Error::Unavailable);
        }
        self.state.i += 1;
        Ok(())
    }

    async fn snapshot(&self, _: Tick) -> Result<State> {
        Ok(self.state.clone())
    }

    fn encode_snapshot(&self, snapshot: &State) -> Result<Vec<u8>> {
        Ok(snapshot.i.to_le_bytes().to_vec())
    }

    async fn restore(&mut self, _: Tick, snapshot: State) -> Result<()> {
        if self.fail_restore.load(Ordering::Acquire) {
            return Err(Error::Unavailable);
        }
        self.state = snapshot;
        Ok(())
    }
}

fn rollback_config() -> RoomConfig {
    let mut config = RoomConfig::default();
    config.input_delay_ticks = 0;
    config.rollback_window_ticks = 4;
    config.snapshot_interval = 1;
    config
}

/// Records every observer/publisher callback in arrival order.
#[derive(Debug, PartialEq, Clone)]
enum Event {
    Rollback(u64, u64),
    ObserverSnapshot(u64),
    Published(u64),
}

#[derive(Default)]
struct Recorder {
    events: Mutex<Vec<Event>>,
}

struct RecordingObserver {
    recorder: Arc<Recorder>,
}

#[async_trait]
impl RoomObserver<Add, State> for RecordingObserver {
    async fn rollback(&self, from: u64, through: u64) -> Result<()> {
        self.recorder
            .events
            .lock()
            .unwrap()
            .push(Event::Rollback(from, through));
        Ok(())
    }

    async fn snapshot(&self, tick: Tick, _snapshot: &State, _hash: StateHash) -> Result<()> {
        self.recorder
            .events
            .lock()
            .unwrap()
            .push(Event::ObserverSnapshot(tick.number));
        Ok(())
    }
}

struct RecordingPublisher {
    recorder: Arc<Recorder>,
}

#[async_trait]
impl SnapshotPublisher<State> for RecordingPublisher {
    async fn publish(&self, snapshot: Snapshot<State>) -> Result<()> {
        self.recorder
            .events
            .lock()
            .unwrap()
            .push(Event::Published(snapshot.tick));
        Ok(())
    }
}

#[tokio::test]
async fn late_command_rolls_back_and_matches_sequential_submission() {
    let room = Room::new("rollback", rollback_config(), Sim::new(0)).unwrap();

    // Tick 1: +2 then step => 3; tick 2: step => 4.
    room.try_submit_at(1, command(1, 1, 2)).unwrap();
    room.advance().await.unwrap();
    room.advance().await.unwrap();
    assert_eq!(room.current_tick(), 2);

    // Late command targeting tick 1 triggers a rollback over ticks 1..=2.
    room.try_submit_at(1, command(2, 1, 5)).unwrap();
    room.advance().await.unwrap();

    let stats = room.stats();
    assert_eq!(stats.rollbacks_completed, 1);
    assert_eq!(stats.rollback_failures, 0);
    assert_eq!(stats.ticks_resimulated, 2);
    assert_eq!(stats.late_commands, 1);
    assert!(!stats.poisoned);
    assert_eq!(room.current_tick(), 3);

    // Tick 1: 2+5+1 = 8; tick 2: +1 = 9; tick 3: +1 = 10.
    assert_eq!(head_state(&room), 10);

    // Reference room: the same two commands handed in on time.
    let reference = Room::new("reference", rollback_config(), Sim::new(0)).unwrap();
    reference.try_submit_at(1, command(1, 1, 2)).unwrap();
    reference.try_submit_at(1, command(2, 1, 5)).unwrap();
    reference.advance().await.unwrap();
    reference.advance().await.unwrap();
    reference.advance().await.unwrap();
    assert_eq!(
        room.canonical_state().await.unwrap(),
        reference.canonical_state().await.unwrap()
    );
}

#[tokio::test]
async fn observer_receives_rollback_interval_and_no_intermediate_confirmation() {
    let recorder = Arc::new(Recorder::default());
    let room = Room::with_observer(
        "observed",
        rollback_config(),
        Sim::new(0),
        Some(Arc::new(RecordingObserver {
            recorder: Arc::clone(&recorder),
        })),
    )
    .unwrap()
    .with_publisher(Arc::new(RecordingPublisher {
        recorder: Arc::clone(&recorder),
    }));

    room.try_submit_at(1, command(1, 1, 2)).unwrap();
    room.advance().await.unwrap(); // tick 1 => 3
    room.advance().await.unwrap(); // tick 2 => 4
    assert_eq!(
        recorder.events.lock().unwrap().clone(),
        vec![
            Event::ObserverSnapshot(1),
            Event::Published(1),
            Event::ObserverSnapshot(2),
            Event::Published(2),
        ]
    );

    // Late input rewrites ticks 1..=2 before tick 3 is produced.
    room.try_submit_at(1, command(2, 1, 5)).unwrap();
    room.advance().await.unwrap();

    let events = recorder.events.lock().unwrap().clone();
    // The replay interval is reported through the observer interface.
    assert!(events.contains(&Event::Rollback(1, 2)));

    // The rollback report must precede every re-confirmed snapshot for the
    // overridden ticks, so no subscriber can see an intermediate rewritten
    // state as a final confirmation. Corrected ticks are re-emitted in order,
    // followed by the freshly produced tick 3.
    let rollback_position = events
        .iter()
        .position(|event| *event == Event::Rollback(1, 2))
        .unwrap();
    assert!(
        events[..rollback_position].iter().all(|event| matches!(
            event,
            Event::ObserverSnapshot(1)
                | Event::ObserverSnapshot(2)
                | Event::Published(1)
                | Event::Published(2)
        )),
        "only the original pre-rollback confirmations may precede the rollback report: {events:?}"
    );
    assert_eq!(
        events,
        vec![
            Event::ObserverSnapshot(1),
            Event::Published(1),
            Event::ObserverSnapshot(2),
            Event::Published(2),
            Event::Rollback(1, 2),
            Event::ObserverSnapshot(1),
            Event::Published(1),
            Event::ObserverSnapshot(2),
            Event::Published(2),
            Event::ObserverSnapshot(3),
            Event::Published(3),
        ]
    );

    // The watch subscriber converges on the corrected latest state.
    assert_eq!(head_state(&room), 10);
    assert_eq!(room.current_tick(), 3);
}

#[tokio::test]
async fn rollback_failure_poisons_room_and_keeps_pre_rollback_state() {
    let sim = Sim::new(0);
    let fail_restore = Arc::clone(&sim.fail_restore);
    let room = Room::new("poison", rollback_config(), sim).unwrap();

    room.try_submit_at(1, command(1, 1, 2)).unwrap();
    room.advance().await.unwrap(); // 3
    room.advance().await.unwrap(); // 4
    let before = room.canonical_state().await.unwrap();

    // Make the checkpoint restore fail when the late input arrives.
    fail_restore.store(true, Ordering::Release);
    room.try_submit_at(1, command(2, 1, 5)).unwrap();
    let error = room.advance().await.unwrap_err();
    assert!(matches!(error, Error::RoomPoisoned(_)), "got {error:?}");

    let stats = room.stats();
    assert_eq!(stats.rollback_failures, 1);
    assert_eq!(stats.rollbacks_completed, 0);
    assert!(stats.poisoned);
    assert!(room.is_poisoned());
    // The tick never advanced and the pre-rollback state survived.
    assert_eq!(room.current_tick(), 2);
    assert_eq!(room.canonical_state().await.unwrap(), before);

    // Later ticks are rejected instead of building on damaged state.
    let next = room.advance().await.unwrap_err();
    assert!(matches!(next, Error::RoomPoisoned(_)));
    assert_eq!(room.current_tick(), 2);
    assert_eq!(room.canonical_state().await.unwrap(), before);
    assert_eq!(room.stats().rollback_failures, 1);

    // New commands are refused while the room is poisoned.
    let rejected = room.try_submit_at(2, command(3, 1, 9));
    assert!(matches!(rejected, Err(Error::RoomPoisoned(_))));
}

#[tokio::test]
async fn rollback_failure_during_replay_restores_pre_rollback_head() {
    let sim = Sim::new(0);
    let fail_next_steps = Arc::clone(&sim.fail_next_steps);
    let room = Room::new("mid-rollback", rollback_config(), sim).unwrap();

    // Build three ticks of history: values 3, 4, 5.
    room.try_submit_at(1, command(1, 1, 2)).unwrap();
    room.advance().await.unwrap();
    room.advance().await.unwrap();
    room.advance().await.unwrap();
    assert_eq!(room.current_tick(), 3);
    let before = room.canonical_state().await.unwrap();

    // The late input rewinds to tick 0's checkpoint; the first replayed step
    // (tick 1) then fails, leaving the simulation partially rewound.
    fail_next_steps.store(1, Ordering::Release);
    room.try_submit_at(1, command(2, 1, 5)).unwrap();
    let error = room.advance().await.unwrap_err();
    assert!(matches!(error, Error::RoomPoisoned(_)), "got {error:?}");

    // The retained head snapshot reloads the exact pre-rollback state.
    assert!(room.is_poisoned());
    assert_eq!(room.current_tick(), 3);
    assert_eq!(room.canonical_state().await.unwrap(), before);
    assert_eq!(head_state(&room), 5);
    assert_eq!(room.stats().rollback_failures, 1);
    assert_eq!(room.stats().rollbacks_completed, 0);
}

#[tokio::test]
async fn duplicate_late_sequence_is_applied_at_most_once() {
    let room = Room::new("duplicate", rollback_config(), Sim::new(0)).unwrap();

    room.try_submit_at(1, command(1, 1, 2)).unwrap();
    room.advance().await.unwrap(); // tick 1 => 3
    room.advance().await.unwrap(); // tick 2 => 4

    // First late copy rewrites history.
    room.try_submit_at(1, command(1, 2, 7)).unwrap();
    room.advance().await.unwrap();
    assert_eq!(room.stats().rollbacks_completed, 1);
    // Tick 1: 2+7+1 = 10; tick 2: 11; tick 3: 12.
    assert_eq!(head_state(&room), 12);

    // A retransmitted copy with the same (player, sequence) must be a no-op.
    room.try_submit_at(1, command(1, 2, 7)).unwrap();
    room.advance().await.unwrap();
    let stats = room.stats();
    assert_eq!(stats.duplicates, 1);
    assert_eq!(stats.rollbacks_completed, 1);
    assert_eq!(stats.late_commands, 1);
    // Tick 4 simply steps: 13.
    assert_eq!(head_state(&room), 13);
}
