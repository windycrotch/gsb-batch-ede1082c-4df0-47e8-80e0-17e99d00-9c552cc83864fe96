//! Tracking of the set of MIDI ports and subscriptions to changes in that set.
//!
//! The port list of a backend is not stable while an application runs: devices are plugged in
//! and removed, and their names can change. This module keeps a snapshot of the port list per
//! direction and lets applications subscribe to the differences between snapshots.
//!
//! The tracker is backend-agnostic. A backend reports its current port list with
//! [`Tracker::observe`] (or supplies it when the first subscriber appears, through
//! [`Tracker::subscribe`]); the tracker computes what changed and tells the subscribers.
//! A batch of changes is always reported to each subscriber with a single callback call, so a
//! subscriber sees a consistent view of what changed together.
//!
//! Callbacks are invoked without any lock of the tracker being held. This means a callback may
//! read the port list or cancel its own subscription without deadlocking. A subscription can
//! also be cancelled from another thread while a callback is running: cancelling waits for the
//! running callback (unless it is the one cancelling) and guarantees that no callback starts
//! after cancellation has returned.

#![deny(missing_docs)]

use std::collections::{HashMap, HashSet};
use std::panic::{catch_unwind, AssertUnwindSafe};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Condvar, Mutex, MutexGuard, OnceLock};
use std::thread::ThreadId;

use log::error;

/// The kind of change that happened to a single port.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum PortChangeKind {
    /// A port that was not in the previous port list appeared.
    Added,
    /// A port that was in the previous port list is gone.
    Removed,
    /// A port is still there, but under a different name.
    Renamed,
}

impl PortChangeKind {
    /// Returns `true` for [`PortChangeKind::Added`].
    pub fn is_added(self) -> bool {
        self == PortChangeKind::Added
    }

    /// Returns `true` for [`PortChangeKind::Removed`].
    pub fn is_removed(self) -> bool {
        self == PortChangeKind::Removed
    }

    /// Returns `true` for [`PortChangeKind::Renamed`].
    pub fn is_renamed(self) -> bool {
        self == PortChangeKind::Renamed
    }
}

/// One change to the set of MIDI ports.
///
/// `id` is the port's stable identifier, exactly the string returned by
/// [`MidiInputPort::id`](crate::MidiInputPort::id) or
/// [`MidiOutputPort::id`](crate::MidiOutputPort::id).
///
/// `name` is the port's current name. For a removed port it is the name the port had while it
/// was present; for a renamed port it is the new name.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PortChange {
    /// What happened to the port.
    pub kind: PortChangeKind,
    /// The port's stable identifier.
    pub id: String,
    /// The port's current name (the last known name for a removed port).
    pub name: String,
}

impl PortChange {
    /// Creates an [`PortChangeKind::Added`] change.
    pub fn added(id: impl Into<String>, name: impl Into<String>) -> Self {
        PortChange {
            kind: PortChangeKind::Added,
            id: id.into(),
            name: name.into(),
        }
    }

    /// Creates an [`PortChangeKind::Removed`] change.
    pub fn removed(id: impl Into<String>, name: impl Into<String>) -> Self {
        PortChange {
            kind: PortChangeKind::Removed,
            id: id.into(),
            name: name.into(),
        }
    }

    /// Creates an [`PortChangeKind::Renamed`] change.
    pub fn renamed(id: impl Into<String>, name: impl Into<String>) -> Self {
        PortChange {
            kind: PortChangeKind::Renamed,
            id: id.into(),
            name: name.into(),
        }
    }
}

/// The callback type used by port change subscriptions.
type Callback = Box<dyn FnMut(&[PortChange]) + Send + 'static>;

/// One entry of a port list snapshot.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct PortEntry {
    pub(crate) id: String,
    pub(crate) name: String,
}

impl PortEntry {
    pub(crate) fn new(id: impl Into<String>, name: impl Into<String>) -> Self {
        PortEntry {
            id: id.into(),
            name: name.into(),
        }
    }
}

/// Tracks the port list of one direction and hands changes to subscribers.
pub(crate) struct Tracker {
    state: Mutex<State>,
}

struct State {
    ports: Arc<Vec<PortEntry>>,
    /// Whether `ports` reflects an enumeration. Before the first enumeration the tracker has no
    /// idea what exists, so it must not report every port as added.
    initialized: bool,
    /// How many times each port id has been removed. A connection that was made before a port
    /// was removed must not become usable again when the same id shows up later.
    epochs: HashMap<String, u64>,
    subscribers: Vec<Arc<Subscriber>>,
}

impl Tracker {
    fn new() -> Self {
        Tracker {
            state: Mutex::new(State {
                ports: Arc::new(Vec::new()),
                initialized: false,
                epochs: HashMap::new(),
                subscribers: Vec::new(),
            }),
        }
    }

    fn lock(&self) -> MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(|e| e.into_inner())
    }

    /// How many times this port id has been removed so far.
    pub(crate) fn epoch(&self, id: &str) -> u64 {
        self.lock().epochs.get(id).copied().unwrap_or(0)
    }

    /// Forgets the snapshot and all removal history, as if no port list had been read yet.
    ///
    /// Only for the crate's own tests, which share one process-wide tracker and must start from
    /// a clean state.
    #[cfg(test)]
    pub(crate) fn reset_for_tests(&self) {
        let mut state = self.lock();
        state.ports = Arc::new(Vec::new());
        state.initialized = false;
        state.epochs.clear();
    }

    /// Whether this port id has been removed after `epoch` was read.
    ///
    /// This only reports removals the tracker has seen. Before anything was observed there is
    /// no tombstone, so a connection is not declared dead just because the tracker is empty.
    pub(crate) fn removed_since(&self, id: &str, epoch: u64) -> bool {
        self.lock()
            .epochs
            .get(id)
            .map(|removals| *removals > epoch)
            .unwrap_or(false)
    }

    /// Adds a subscriber, initializing the snapshot from `ports` if this tracker has not been
    /// fed a port list yet.
    ///
    /// Changes between the previous snapshot and `ports` are reported to subscribers that were
    /// already subscribed. The new subscriber only sees changes that happen from now on; ports
    /// that already exist are not reported as added.
    pub(crate) fn subscribe(
        self: &Arc<Self>,
        ports: Vec<PortEntry>,
        callback: Callback,
    ) -> PortChangeSubscription {
        let subscriber = Arc::new(Subscriber::new(callback));

        let (changes, existing) = {
            let mut state = self.lock();
            let previous = std::mem::replace(&mut state.ports, Arc::new(ports));
            let current = state.ports.clone();
            let changes = if state.initialized {
                Self::diff(&previous, &current, &mut state.epochs)
            } else {
                state.initialized = true;
                Vec::new()
            };
            let existing = state.subscribers.clone();
            state.subscribers.push(subscriber.clone());
            (changes, existing)
        };

        if !changes.is_empty() {
            for subscriber in existing {
                subscriber.deliver(&changes);
            }
        }

        PortChangeSubscription {
            tracker: self.clone(),
            subscriber,
        }
    }

    /// Reports the current port list. Subscribers get the differences, as one batch.
    ///
    /// Returns the changes that were reported. An empty result means the port list did not
    /// change (or the first enumeration just happened).
    pub(crate) fn observe(&self, ports: Vec<PortEntry>) -> Vec<PortChange> {
        let (changes, subscribers) = {
            let mut state = self.lock();
            let previous = std::mem::replace(&mut state.ports, Arc::new(ports));
            let current = state.ports.clone();
            let changes = if state.initialized {
                Self::diff(&previous, &current, &mut state.epochs)
            } else {
                state.initialized = true;
                Vec::new()
            };
            let subscribers = if changes.is_empty() {
                Vec::new()
            } else {
                state.subscribers.clone()
            };
            (changes, subscribers)
        };

        for subscriber in subscribers {
            subscriber.deliver(&changes);
        }
        changes
    }

    fn remove(&self, subscriber: &Arc<Subscriber>) {
        {
            let mut state = self.lock();
            state
                .subscribers
                .retain(|existing| !Arc::ptr_eq(existing, subscriber));
        }
        subscriber.cancel();
    }

    /// Computes the changes from `old` to `new` and updates the removal epochs.
    ///
    /// Removals come first, in their old order, so that consumers can release what they hold
    /// before new ports (which may reuse an id) arrive. Additions and renames follow in the
    /// order of the new list.
    fn diff(
        old: &[PortEntry],
        new: &[PortEntry],
        epochs: &mut HashMap<String, u64>,
    ) -> Vec<PortChange> {
        let new_ids: HashSet<&str> = new.iter().map(|port| port.id.as_str()).collect();
        let mut changes = Vec::new();

        for port in old {
            if !new_ids.contains(port.id.as_str()) {
                *epochs.entry(port.id.clone()).or_insert(0) += 1;
                changes.push(PortChange::removed(port.id.clone(), port.name.clone()));
            }
        }

        for port in new {
            match old.iter().find(|previous| previous.id == port.id) {
                None => changes.push(PortChange::added(port.id.clone(), port.name.clone())),
                Some(previous) if previous.name != port.name => {
                    changes.push(PortChange::renamed(port.id.clone(), port.name.clone()));
                }
                Some(_) => {}
            }
        }

        changes
    }
}

/// A live subscription to port changes.
///
/// Dropping the subscription cancels it. After cancellation has returned, no callback starts
/// any more. If a callback is running while another thread cancels the subscription,
/// cancellation waits for that callback to finish first (a callback that cancels its own
/// subscription cannot wait for itself and returns immediately).
pub struct PortChangeSubscription {
    tracker: Arc<Tracker>,
    subscriber: Arc<Subscriber>,
}

impl PortChangeSubscription {
    /// Cancels the subscription and releases its callback.
    pub fn unsubscribe(self) {
        self.tracker.remove(&self.subscriber);
    }

    /// Whether the subscription is still active.
    pub fn is_active(&self) -> bool {
        self.subscriber.is_active()
    }

    /// Returns a token that refers to this subscription without keeping it active.
    ///
    /// This is useful to cancel a subscription from inside its own callback.
    pub fn weak_handle(&self) -> PortChangeHandle {
        PortChangeHandle {
            tracker: Arc::downgrade(&self.tracker),
            subscriber: Arc::downgrade(&self.subscriber),
        }
    }
}

impl Drop for PortChangeSubscription {
    fn drop(&mut self) {
        self.tracker.remove(&self.subscriber);
    }
}

/// A weak reference to a [`PortChangeSubscription`].
///
/// Unlike the subscription itself, a handle does not keep the subscription alive. It can be
/// cloned and stored in the callback of the subscription, which makes it possible for a
/// subscription to cancel itself.
#[derive(Clone)]
pub struct PortChangeHandle {
    tracker: std::sync::Weak<Tracker>,
    subscriber: std::sync::Weak<Subscriber>,
}

impl PortChangeHandle {
    /// Cancels the subscription if it is still alive.
    pub fn unsubscribe(&self) {
        if let (Some(tracker), Some(subscriber)) =
            (self.tracker.upgrade(), self.subscriber.upgrade())
        {
            tracker.remove(&subscriber);
        }
    }

    /// Whether the subscription is still alive and active.
    pub fn is_active(&self) -> bool {
        self.subscriber
            .upgrade()
            .map(|subscriber| subscriber.is_active())
            .unwrap_or(false)
    }
}

struct Subscriber {
    active: AtomicBool,
    inner: Mutex<SubscriberInner>,
    finished: Condvar,
}

struct SubscriberInner {
    callback: Option<Callback>,
    delivering: bool,
    /// The thread that is currently running the callback, if any.
    delivering_thread: Option<ThreadId>,
    /// Changes that arrived while a callback was running. They are delivered after the running
    /// callback returns, never re-entrantly.
    pending: Vec<PortChange>,
}

impl Subscriber {
    fn new(callback: Callback) -> Self {
        Subscriber {
            active: AtomicBool::new(true),
            inner: Mutex::new(SubscriberInner {
                callback: Some(callback),
                delivering: false,
                delivering_thread: None,
                pending: Vec::new(),
            }),
            finished: Condvar::new(),
        }
    }

    fn is_active(&self) -> bool {
        self.active.load(Ordering::Acquire)
    }

    fn lock(&self) -> MutexGuard<'_, SubscriberInner> {
        self.inner.lock().unwrap_or_else(|e| e.into_inner())
    }

    /// Cancels the subscription.
    ///
    /// If another thread is running a callback right now, this waits until it returns, so that
    /// after `cancel` returns no callback can start (or still be running). If the current
    /// thread is the one running the callback, there is nobody to wait for.
    fn cancel(&self) {
        self.active.store(false, Ordering::Release);
        let mut inner = self.lock();
        inner.callback.take();
        let current = std::thread::current().id();
        while inner.delivering && inner.delivering_thread != Some(current) {
            inner = self.finished.wait(inner).unwrap_or_else(|e| e.into_inner());
        }
    }

    /// Delivers one batch to the callback, serializing concurrent deliveries.
    fn deliver(&self, changes: &[PortChange]) {
        let mut inner = self.lock();
        if !self.is_active() {
            return;
        }
        inner.pending.extend_from_slice(changes);
        if inner.delivering {
            // A callback is running (on this thread because of a nested change, or on another
            // thread). It will pick up the pending changes when it is done.
            return;
        }
        inner.delivering = true;
        inner.delivering_thread = Some(std::thread::current().id());

        loop {
            if !self.is_active() {
                break;
            }
            let batch = std::mem::take(&mut inner.pending);
            if batch.is_empty() {
                // No changes left. Mark delivery as finished under the same lock that was
                // checked, so a change queued by another thread from here on starts a new
                // delivery instead of being dropped.
                inner.delivering = false;
                inner.delivering_thread = None;
                self.finished.notify_all();
                return;
            }
            let Some(mut callback) = inner.callback.take() else {
                break;
            };
            // Release the lock while running the callback. This lets the callback read the
            // port list, cancel its own subscription, or trigger further changes.
            drop(inner);
            let result = catch_unwind(AssertUnwindSafe(|| callback(&batch)));
            if result.is_err() {
                error!("A MIDI port change callback panicked. The change was dropped.");
            }
            inner = self.lock();
            if self.is_active() {
                inner.callback = Some(callback);
            }
            // Otherwise the callback is dropped here, which is safe: nothing else has a
            // reference to it.
        }

        inner.delivering = false;
        inner.delivering_thread = None;
        inner.pending.clear();
        self.finished.notify_all();
    }
}

static INPUT: OnceLock<Arc<Tracker>> = OnceLock::new();
static OUTPUT: OnceLock<Arc<Tracker>> = OnceLock::new();

pub(crate) fn input() -> &'static Arc<Tracker> {
    INPUT.get_or_init(|| Arc::new(Tracker::new()))
}

pub(crate) fn output() -> &'static Arc<Tracker> {
    OUTPUT.get_or_init(|| Arc::new(Tracker::new()))
}
