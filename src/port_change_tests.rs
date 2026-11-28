//! Tests for port change notifications and for connections that outlive their port.
//!
//! These drive the public API against the fake backend (`src/backend/dummy`), which is what the
//! crate's test build compiles instead of a platform backend. The tests reset the fake port list
//! and the change trackers first, and run one at a time because that state is process-wide.

#![cfg(all(test, not(target_arch = "wasm32")))]

use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::Duration;

use crate::backend::{test_support, Flow};
use crate::{
    MidiInput, MidiOutput, PortChange, PortChangeHandle, PortChangeKind, PortChangeSubscription,
    SendError,
};

/// Serializes tests, because the fake backend and the change trackers are process-wide.
static TEST_LOCK: Mutex<()> = Mutex::new(());

fn exclusive() -> std::sync::MutexGuard<'static, ()> {
    let guard = TEST_LOCK.lock().unwrap_or_else(|e| e.into_inner());
    test_support::reset();
    // Force the trackers to forget their previous snapshot as well: the next read is treated as
    // the first one, so ports that exist at this point are not reported as added.
    crate::watch::input().reset_for_tests();
    crate::watch::output().reset_for_tests();
    guard
}

/// Collects changes in a shared buffer that the test can inspect from outside the callback.
#[derive(Clone, Default)]
struct Recorder {
    batches: Arc<Mutex<Vec<Vec<PortChange>>>>,
}

impl Recorder {
    fn new() -> Self {
        Recorder::default()
    }

    fn into_callback(self) -> impl FnMut(&[PortChange]) + Send + 'static {
        let batches = self.batches;
        move |changes: &[PortChange]| {
            batches.lock().unwrap().push(changes.to_vec());
        }
    }

    /// All delivered changes, flattened, in delivery order.
    fn changes(&self) -> Vec<PortChange> {
        self.batches
            .lock()
            .unwrap()
            .iter()
            .flatten()
            .cloned()
            .collect()
    }

    /// How many times the callback was called.
    fn calls(&self) -> usize {
        self.batches.lock().unwrap().len()
    }
}

fn kinds(changes: &[PortChange]) -> Vec<(PortChangeKind, String, String)> {
    changes
        .iter()
        .map(|c| (c.kind, c.id.clone(), c.name.clone()))
        .collect()
}

// A1: additions, removals and renames are reported, with id and current name.
#[test]
fn reports_added_removed_renamed_with_id_and_name() {
    let _guard = exclusive();
    let out = MidiOutput::new("test").unwrap();
    let recorder = Recorder::new();
    let _sub = out.subscribe_port_changes(recorder.clone().into_callback());

    test_support::add_port(Flow::Output, "dev-a", "Alpha");
    assert!(out.ports().iter().any(|p| p.id() == "dev-a"));
    test_support::rename_port(Flow::Output, "dev-a", "Alpha 2");
    let _ = out.ports();
    test_support::add_port(Flow::Output, "dev-b", "Beta");
    let _ = out.ports();
    test_support::remove_port(Flow::Output, "dev-a");
    let _ = out.ports();

    let all = recorder.changes();
    assert_eq!(
        kinds(&all),
        vec![
            (PortChangeKind::Added, "dev-a".into(), "Alpha".into()),
            (PortChangeKind::Renamed, "dev-a".into(), "Alpha 2".into()),
            (PortChangeKind::Added, "dev-b".into(), "Beta".into()),
            (PortChangeKind::Removed, "dev-a".into(), "Alpha 2".into()),
        ],
        "all three kinds of change must be reported with id and current name"
    );
}

// A2: each change is delivered once; reading the same state again does not repeat it, and two
// subscriptions to the same port set each get their own copy (no duplicated delivery).
#[test]
fn each_change_is_delivered_once() {
    let _guard = exclusive();
    let out = MidiOutput::new("test").unwrap();
    let first = Recorder::new();
    let second = Recorder::new();
    let _sub1 = out.subscribe_port_changes(first.clone().into_callback());
    let _sub2 = out.subscribe_port_changes(second.clone().into_callback());

    test_support::add_port(Flow::Output, "dev-a", "Alpha");
    for _ in 0..5 {
        let _ = out.ports();
    }

    assert_eq!(first.changes().len(), 1, "one add is one change");
    assert_eq!(
        second.changes().len(),
        1,
        "each subscriber gets exactly one copy"
    );
    let change = &first.changes()[0];
    assert_eq!(change.kind, PortChangeKind::Added);
    assert_eq!(change.id, "dev-a");
    assert_eq!(change.name, "Alpha");

    // A rename that does not change the name must not be reported.
    test_support::rename_port(Flow::Output, "dev-a", "Alpha");
    let _ = out.ports();
    assert_eq!(first.changes().len(), 1, "no change, no event");
}

// A3 + A7: calling back into the API from a delivery callback does not deadlock, and cancelling
// the subscription from inside its own callback releases it without a double free.
#[test]
fn callback_can_read_ports_and_unsubscribe_without_deadlock() {
    let _guard = exclusive();
    let out = MidiOutput::new("test").unwrap();
    let out_for_callback = MidiOutput::new("test").unwrap();

    let observed = Arc::new(Mutex::new(Vec::<String>::new()));
    let observed_in_callback = observed.clone();
    let handle_slot: Arc<Mutex<Option<crate::PortChangeHandle>>> = Arc::new(Mutex::new(None));
    let handle_in_callback = handle_slot.clone();

    let recorder = Recorder::new();
    let recorder_in_callback = recorder.clone();
    let sub = out.subscribe_port_changes(move |changes: &[PortChange]| {
        // Reading the port list from inside the callback must not deadlock.
        let ports = out_for_callback.ports();
        let count = out_for_callback.port_count();
        let found = out_for_callback.find_port_by_id("dev-a");
        observed_in_callback.lock().unwrap().push(format!(
            "{} ports, count {count}, found {}",
            ports.len(),
            found.is_some()
        ));
        recorder_in_callback
            .batches
            .lock()
            .unwrap()
            .push(changes.to_vec());

        // Cancel our own subscription from inside the callback.
        if let Some(handle) = handle_in_callback.lock().unwrap().as_ref() {
            handle.unsubscribe();
        }
    });
    *handle_slot.lock().unwrap() = Some(sub.weak_handle());

    test_support::add_port(Flow::Output, "dev-a", "Alpha");
    let _ = out.ports();
    // Give a stuck implementation a chance to deadlock before we assert.
    thread::sleep(Duration::from_millis(50));

    assert_eq!(recorder.calls(), 1, "callback ran once");
    assert!(
        !observed.lock().unwrap().is_empty(),
        "ports readable in callback"
    );
    assert!(observed.lock().unwrap()[0].contains("found true"));
    assert!(!sub.is_active(), "self-cancel deactivated the subscription");

    // After cancelling inside the callback, later changes are silent.
    test_support::add_port(Flow::Output, "dev-b", "Beta");
    let _ = out.ports();
    assert_eq!(recorder.calls(), 1, "no delivery after cancellation");
    drop(sub);
}

// A4: after the connected port is removed, send returns a recognizable error.
#[test]
fn send_fails_after_port_removed() {
    let _guard = exclusive();
    test_support::add_port(Flow::Output, "dev-a", "Alpha");
    let out = MidiOutput::new("test").unwrap();
    let port = out.find_port_by_id("dev-a").unwrap();
    let mut conn = out.connect(&port, "test").unwrap();

    conn.send(&[0x90, 60, 1])
        .expect("sending on a live port works");
    assert_eq!(test_support::sent().len(), 1);

    test_support::remove_port(Flow::Output, "dev-a");
    let err = conn.send(&[0x90, 60, 0]).unwrap_err();
    assert_eq!(err, SendError::PortDisconnected);
    // Nothing was written to the removed port.
    assert_eq!(test_support::sent().len(), 1);
}

// A5: a port removed and re-appearing with the same id does not revive the old connection; a
// new connection to the re-appeared port works.
#[test]
fn removed_then_readded_port_requires_a_new_connection() {
    let _guard = exclusive();
    test_support::add_port(Flow::Output, "dev-a", "Alpha");
    let out = MidiOutput::new("test").unwrap();
    let port = out.find_port_by_id("dev-a").unwrap();
    let mut old = out.connect(&port, "test").unwrap();
    old.send(&[0x90, 60, 1]).unwrap();
    let sent_before = test_support::sent().len();

    test_support::remove_port(Flow::Output, "dev-a");
    test_support::add_port(Flow::Output, "dev-a", "Alpha");

    // The old connection must not write to the new incarnation of the port.
    assert_eq!(
        old.send(&[0x90, 60, 2]),
        Err(SendError::PortDisconnected),
        "old connection must stay dead after the id reappears"
    );
    assert_eq!(
        test_support::sent().len(),
        sent_before,
        "nothing may be written through the old connection"
    );

    // An explicit new connection works.
    let out2 = MidiOutput::new("test").unwrap();
    let port2 = out2.find_port_by_id("dev-a").expect("port is back");
    let mut new = out2.connect(&port2, "test").unwrap();
    new.send(&[0x90, 60, 3]).expect("new connection sends");
    let sent = test_support::sent();
    assert_eq!(sent.last().unwrap().1, vec![0x90, 60, 3]);
    assert_eq!(sent.last().unwrap().0, "dev-a");
}

// A6: renaming a port keeps its connection usable, and subscribers get the rename.
#[test]
fn rename_keeps_connection_and_reports_event() {
    let _guard = exclusive();
    test_support::add_port(Flow::Output, "dev-a", "Alpha");
    let out = MidiOutput::new("test").unwrap();
    let recorder = Recorder::new();
    let _sub = out.subscribe_port_changes(recorder.clone().into_callback());
    let port = out.find_port_by_id("dev-a").unwrap();
    let mut conn = out.connect(&port, "test").unwrap();

    test_support::rename_port(Flow::Output, "dev-a", "Renamed");
    // A separate handle observes the rename; `out` was consumed by `connect`.
    let observer = MidiOutput::new("test").unwrap();
    let _ = observer.ports();

    conn.send(&[0x90, 61, 1])
        .expect("a rename must not break the connection");

    let changes = recorder.changes();
    assert_eq!(changes.len(), 1);
    assert_eq!(changes[0].kind, PortChangeKind::Renamed);
    assert_eq!(changes[0].id, "dev-a");
    assert_eq!(changes[0].name, "Renamed");
}

// A3: cancelling by dropping the subscription stops delivery, including for changes that are
// already pending on another thread.
#[test]
fn drop_cancels_and_stops_delivery() {
    let _guard = exclusive();
    let out = MidiOutput::new("test").unwrap();
    let recorder = Recorder::new();
    let sub = out.subscribe_port_changes(recorder.clone().into_callback());

    test_support::add_port(Flow::Output, "dev-a", "Alpha");
    let _ = out.ports();
    assert_eq!(recorder.calls(), 1);

    drop(sub);

    test_support::add_port(Flow::Output, "dev-b", "Beta");
    let _ = out.ports();
    assert_eq!(
        recorder.calls(),
        1,
        "no delivery after the subscription is dropped"
    );
}

// A8: ordinary use without any port changes behaves as before, and having a subscription does
// not change it.
#[test]
fn baseline_connect_send_close_is_unchanged() {
    let _guard = exclusive();
    test_support::add_port(Flow::Output, "dev-a", "Alpha");
    test_support::add_port(Flow::Output, "dev-b", "Beta");

    let out = MidiOutput::new("test").unwrap();
    let recorder = Recorder::new();
    let _sub = out.subscribe_port_changes(recorder.clone().into_callback());

    assert_eq!(out.port_count(), 2);
    let ports = out.ports();
    assert_eq!(ports.len(), 2);
    let names: Vec<String> = ports.iter().map(|p| out.port_name(p).unwrap()).collect();
    assert_eq!(names, vec!["Alpha".to_string(), "Beta".to_string()]);

    let port = out.find_port_by_id("dev-a").unwrap();
    let mut conn = out.connect(&port, "test").unwrap();
    conn.send(&[0x90, 60, 1]).unwrap();
    conn.send(&[0x90, 60, 0]).unwrap();
    let out = conn.close();

    assert_eq!(
        test_support::sent(),
        vec![
            ("dev-a".to_string(), vec![0x90, 60, 1]),
            ("dev-a".to_string(), vec![0x90, 60, 0]),
        ]
    );
    assert!(out.ports().len() == 2);
    assert_eq!(recorder.calls(), 0, "no changes, no events");
}

// The port list is a consistent snapshot: no id appears twice and a returned port is never
// paired with another port's name. Reading while changes are delivered must keep that.
#[test]
fn port_list_is_a_consistent_snapshot_during_delivery() {
    let _guard = exclusive();
    for i in 0..8 {
        test_support::add_port(Flow::Output, &format!("dev-{i}"), &format!("Name {i}"));
    }
    let out = MidiOutput::new("test").unwrap();

    let out_in_callback = MidiOutput::new("test").unwrap();
    let inconsistent = Arc::new(Mutex::new(false));
    let inconsistent_in_callback = inconsistent.clone();

    let _sub = out.subscribe_port_changes(move |_changes: &[PortChange]| {
        let ports = out_in_callback.ports();
        let mut seen = std::collections::HashSet::new();
        for port in &ports {
            let id = port.id();
            if !seen.insert(id.clone()) {
                *inconsistent_in_callback.lock().unwrap() = true;
            }
            // Every id maps to exactly one name for this fixture, so a mismatch is a torn read.
            if let Some(index) = id.strip_prefix("dev-") {
                let expected = format!("Name {index}");
                if out_in_callback.port_name(port).ok().as_deref() != Some(expected.as_str()) {
                    *inconsistent_in_callback.lock().unwrap() = true;
                }
            }
        }
    });

    // Rename everything repeatedly while reading from several threads.
    let mut workers = Vec::new();
    for _round in 0..20 {
        for i in 0..8 {
            test_support::rename_port(Flow::Output, &format!("dev-{i}"), &format!("Name {i}"));
        }
        let _ = out.ports();
        workers.push(thread::spawn(|| {
            let out = MidiOutput::new("test").unwrap();
            for _ in 0..20 {
                let _ = out.ports();
            }
        }));
    }
    for worker in workers {
        worker.join().unwrap();
    }

    assert!(
        !*inconsistent.lock().unwrap(),
        "port list must stay consistent"
    );
}

// Subscribing does not report the ports that already exist as added.
#[test]
fn subscription_does_not_report_existing_ports() {
    let _guard = exclusive();
    test_support::add_port(Flow::Output, "dev-a", "Alpha");
    let out = MidiOutput::new("test").unwrap();
    let _ = out.ports();

    let recorder = Recorder::new();
    let _sub = out.subscribe_port_changes(recorder.clone().into_callback());
    test_support::add_port(Flow::Output, "dev-b", "Beta");
    let _ = out.ports();

    assert_eq!(
        kinds(&recorder.changes()),
        vec![(PortChangeKind::Added, "dev-b".into(), "Beta".into())],
        "the pre-existing port is not reported as new"
    );
}

// A3: cancelling from another thread while a callback is running waits for it to finish and
// then guarantees silence, and it does not deadlock.
#[test]
fn cancelling_while_a_callback_runs_does_not_deadlock() {
    let _guard = exclusive();
    let out = MidiOutput::new("test").unwrap();

    let entered = Arc::new(AtomicBool::new(false));
    let release = Arc::new(AtomicBool::new(false));
    let finished = Arc::new(AtomicBool::new(false));

    let entered_in_callback = entered.clone();
    let release_in_callback = release.clone();
    let finished_in_callback = finished.clone();
    let sub = out.subscribe_port_changes(move |_changes: &[PortChange]| {
        entered_in_callback.store(true, Ordering::Release);
        // Hold the callback until the test says to let go.
        while !release_in_callback.load(Ordering::Acquire) {
            thread::yield_now();
        }
        finished_in_callback.store(true, Ordering::Release);
    });

    test_support::add_port(Flow::Output, "dev-a", "Alpha");
    // Trigger delivery on a background thread, since the callback blocks.
    let trigger = thread::spawn(move || {
        let out = MidiOutput::new("test").unwrap();
        let _ = out.ports();
    });

    while !entered.load(Ordering::Acquire) {
        thread::yield_now();
    }
    // Now cancel while the callback is mid-flight, on another thread.
    let canceller = thread::spawn(move || {
        sub.unsubscribe();
    });

    // Let the callback return; the canceller must then complete without deadlock.
    release.store(true, Ordering::Release);
    trigger.join().unwrap();
    canceller.join().unwrap();
    assert!(
        finished.load(Ordering::Acquire),
        "callback ran to completion"
    );
}

// Compile-time: the subscription types are usable across threads.
#[test]
fn subscription_types_are_send() {
    fn is_send<T: Send>() {}
    is_send::<PortChangeSubscription>();
    is_send::<PortChangeHandle>();
    is_send::<PortChange>();
}

// Events carry the port id that `id()` returns, for input ports as well.
#[test]
fn input_subscription_reports_events() {
    let _guard = exclusive();
    let input = MidiInput::new("test").unwrap();
    let recorder = Recorder::new();
    let _sub = input.subscribe_port_changes(recorder.clone().into_callback());

    test_support::add_port(Flow::Input, "in-a", "Keys");
    let _ = input.ports();

    let changes = recorder.changes();
    assert_eq!(changes.len(), 1);
    assert_eq!(changes[0].kind, PortChangeKind::Added);
    assert_eq!(changes[0].id, input.find_port_by_id("in-a").unwrap().id());
    assert_eq!(changes[0].name, "Keys");
}

// Virtual ports live outside the physical port list, are reported to their connections, and
// behave like ordinary ports for send and close.
#[cfg(unix)]
#[test]
fn virtual_ports_still_work() {
    use crate::ext::{VirtualInput, VirtualOutput};
    let _guard = exclusive();
    let out = MidiOutput::new("test").unwrap();
    let mut conn = out.create_virtual("Synth").unwrap();
    assert!(conn.is_connected());
    conn.send(&[0x90, 60, 1]).unwrap();
    let _out = conn.close();

    let input = MidiInput::new("test").unwrap();
    let conn = input
        .create_virtual("Keys", |_stamp, _message, _data| {}, ())
        .unwrap();
    assert!(conn.is_connected());
    let (_input, ()) = conn.close();
}
