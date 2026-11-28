#![deny(missing_docs)]

use std::collections::HashSet;

use backend::{
    MidiInput as MidiInputImpl, MidiInputConnection as MidiInputConnectionImpl,
    MidiInputPort as MidiInputPortImpl, MidiOutput as MidiOutputImpl,
    MidiOutputConnection as MidiOutputConnectionImpl, MidiOutputPort as MidiOutputPortImpl,
};
use errors::*;

use crate::watch::{self, PortChange, PortChangeSubscription, PortEntry};
use crate::{backend, errors, Ignore, InitError};

/// Reads the current input ports and the matching port list snapshot.
///
/// Every id and name in the snapshot comes from the same enumeration and the same port object,
/// so an id is never paired with another port's name. If a backend were to report the same id
/// twice, only the first occurrence is kept, so a snapshot never contains an id in two places.
fn input_snapshot(imp: &MidiInputImpl) -> (MidiInputPorts, Vec<PortEntry>) {
    let ports = imp.ports_internal();
    let mut entries = Vec::with_capacity(ports.len());
    let mut kept = Vec::with_capacity(ports.len());
    let mut seen = HashSet::with_capacity(ports.len());
    for port in ports {
        let id = port.id();
        if !seen.insert(id.clone()) {
            continue;
        }
        let name = imp.port_name(&port.imp).unwrap_or_default();
        entries.push(PortEntry::new(id, name));
        kept.push(port);
    }
    (kept, entries)
}

/// Reads the current output ports and the matching port list snapshot.
///
/// See [`input_snapshot`] for the consistency guarantees.
fn output_snapshot(imp: &MidiOutputImpl) -> (MidiOutputPorts, Vec<PortEntry>) {
    let ports = imp.ports_internal();
    let mut entries = Vec::with_capacity(ports.len());
    let mut kept = Vec::with_capacity(ports.len());
    let mut seen = HashSet::with_capacity(ports.len());
    for port in ports {
        let id = port.id();
        if !seen.insert(id.clone()) {
            continue;
        }
        let name = imp.port_name(&port.imp).unwrap_or_default();
        entries.push(PortEntry::new(id, name));
        kept.push(port);
    }
    (kept, entries)
}

/// Trait that abstracts over input and output ports.
pub trait MidiIO {
    /// Type of an input or output port structure.
    type Port: Clone;

    /// Get a collection of all MIDI input or output ports.
    /// The resulting vector contains one object per port, which you can use to
    /// query metadata about the port or connect to it.
    fn ports(&self) -> Vec<Self::Port>;

    /// Get the number of available MIDI input or output ports.
    fn port_count(&self) -> usize;

    /// Get the name of a specified MIDI input or output port.
    ///
    /// An error will be returned when the port is no longer valid
    /// (e.g. the respective device has been disconnected).
    fn port_name(&self, port: &Self::Port) -> Result<String, PortInfoError>;
}

/// An object representing a single input port.
/// How the port is identified internally is backend-dependent.
/// If the backend allows it, port objects remain valid when
/// other ports in the system change (i.e. it is not just an index).
///
/// Use the `ports` method of a `MidiInput` instance to obtain
/// available ports.
#[derive(Clone, PartialEq)]
pub struct MidiInputPort {
    pub(crate) imp: MidiInputPortImpl,
}

impl MidiInputPort {
    /// Get a unique stable identifier for this port.
    /// This identifier must be treated as an opaque string.
    pub fn id(&self) -> String {
        self.imp.id()
    }
}

/// A collection of input ports.
pub type MidiInputPorts = Vec<MidiInputPort>;

/// An instance of `MidiInput` is required for anything related to MIDI input.
/// Create one with `MidiInput::new`.
pub struct MidiInput {
    //ignore_flags: Ignore
    imp: MidiInputImpl,
}

impl MidiInput {
    /// Creates a new `MidiInput` object that is required for any MIDI input functionality.
    pub fn new(client_name: &str) -> Result<Self, InitError> {
        MidiInputImpl::new(client_name).map(|imp| MidiInput { imp })
    }

    /// Set flags to decide what kind of messages should be ignored (i.e., filtered out)
    /// by this `MidiInput`. By default, no messages are ignored.
    pub fn ignore(&mut self, flags: Ignore) {
        self.imp.ignore(flags);
    }

    /// Get a collection of all MIDI input ports that *midir* can connect to.
    /// The resulting vector contains one object per port, which you can use to
    /// query metadata about the port or connect to it in order to receive
    /// MIDI messages.
    ///
    /// When a [`subscribe_port_changes`](MidiInput::subscribe_port_changes)
    /// subscription is active, reading the ports also refreshes the port list
    /// that changes are detected from.
    pub fn ports(&self) -> MidiInputPorts {
        self.ports_and_refresh().0
    }

    /// Reads the ports and updates the change tracker, so that changes are noticed even when
    /// nobody subscribed.
    fn ports_and_refresh(&self) -> (MidiInputPorts, Vec<PortEntry>) {
        let (ports, entries) = input_snapshot(&self.imp);
        watch::input().observe(entries.clone());
        (ports, entries)
    }

    /// Get the number of available MIDI input ports that *midir* can connect to.
    pub fn port_count(&self) -> usize {
        self.imp.port_count()
    }

    /// Subscribe to changes of the set of MIDI input ports.
    ///
    /// `callback` is called with the changes that happened since the previous call: ports
    /// that appeared, ports that went away, and ports that were renamed. All changes that are
    /// detected at the same time are passed in one call, in one batch. Removals are listed
    /// before additions and renames.
    ///
    /// Ports that already exist when the subscription is made are not reported as added. Each
    /// subscription is independent: subscribing twice delivers every change to both callbacks.
    ///
    /// Checking for changes happens when the port list is read, either through
    /// [`ports`](MidiInput::ports) or by the callback of a subscription to the other direction.
    /// The callback runs on whichever thread noticed the change, never with an internal lock
    /// held. This means the callback may read the port list or even cancel its own
    /// subscription.
    ///
    /// The subscription is cancelled when the returned [`PortChangeSubscription`] is dropped.
    /// After cancellation, no callback starts any more.
    ///
    /// This works with every backend, and needs no feature flags. Backends that can notice port
    /// changes on their own may report them sooner, but all of them report them no later than
    /// the next time the port list is read.
    pub fn subscribe_port_changes<F>(&self, mut callback: F) -> PortChangeSubscription
    where
        F: FnMut(&[PortChange]) + Send + 'static,
    {
        let (_, entries) = input_snapshot(&self.imp);
        watch::input().subscribe(entries, Box::new(move |changes| callback(changes)))
    }

    /// Get the name of a specified MIDI input port.
    ///
    /// An error will be returned when the port is no longer valid
    /// (e.g. the respective device has been disconnected).
    pub fn port_name(&self, port: &MidiInputPort) -> Result<String, PortInfoError> {
        self.imp.port_name(&port.imp)
    }

    /// Get a MIDI input port by its unique identifier.
    pub fn find_port_by_id(&self, id: &str) -> Option<MidiInputPort> {
        self.ports().into_iter().find(|port| port.id() == id)
    }

    /// Connect to a specified MIDI input port in order to receive messages.
    /// For each incoming MIDI message, the provided `callback` function will
    /// be called. The first parameter of the callback function is a timestamp
    /// (in microseconds) designating the time since some unspecified point in
    /// the past (which will not change during the lifetime of a
    /// `MidiInputConnection`). The second parameter contains the actual bytes
    /// of the MIDI message.
    ///
    /// Additional data that should be passed whenever the callback is
    /// invoked can be specified by `data`. Use the empty tuple `()` if
    /// you do not want to pass any additional data.
    ///
    /// The connection will be kept open as long as the returned
    /// `MidiInputConnection` is kept alive.
    ///
    /// The `port_name` is an additional name that will be assigned to the
    /// connection. It is only used by some backends.
    ///
    /// An error will be returned when the port is no longer valid
    /// (e.g. the respective device has been disconnected).
    pub fn connect<F, T: Send>(
        self,
        port: &MidiInputPort,
        port_name: &str,
        callback: F,
        data: T,
    ) -> Result<MidiInputConnection<T>, ConnectError<MidiInput>>
    where
        F: FnMut(u64, &[u8], &mut T) + Send + 'static,
    {
        match self.imp.connect(&port.imp, port_name, callback, data) {
            Ok(imp) => Ok(MidiInputConnection { imp }),
            Err(imp) => {
                let kind = imp.kind();
                Err(ConnectError::new(
                    kind,
                    MidiInput {
                        imp: imp.into_inner(),
                    },
                ))
            }
        }
    }
}

impl MidiIO for MidiInput {
    type Port = MidiInputPort;

    fn ports(&self) -> MidiInputPorts {
        MidiInput::ports(self)
    }

    fn port_count(&self) -> usize {
        MidiInput::port_count(self)
    }

    fn port_name(&self, port: &MidiInputPort) -> Result<String, PortInfoError> {
        MidiInput::port_name(self, port)
    }
}

#[cfg(unix)]
impl<T: Send> crate::ext::VirtualInput<T> for MidiInput {
    fn create_virtual<F>(
        self,
        port_name: &str,
        callback: F,
        data: T,
    ) -> Result<MidiInputConnection<T>, ConnectError<Self>>
    where
        F: FnMut(u64, &[u8], &mut T) + Send + 'static,
    {
        match self.imp.create_virtual(port_name, callback, data) {
            Ok(imp) => Ok(MidiInputConnection { imp }),
            Err(imp) => {
                let kind = imp.kind();
                Err(ConnectError::new(
                    kind,
                    MidiInput {
                        imp: imp.into_inner(),
                    },
                ))
            }
        }
    }
}

/// Represents an open connection to a MIDI input port.
pub struct MidiInputConnection<T: 'static> {
    imp: MidiInputConnectionImpl<T>,
}

impl<T> MidiInputConnection<T> {
    /// Closes the connection. The returned values allow you to
    /// inspect the additional data passed to the callback (the `data`
    /// parameter of `connect`), or to reuse the `MidiInput` object,
    /// but they can be safely ignored.
    ///
    /// This works whether or not the port has been removed in the meantime.
    pub fn close(self) -> (MidiInput, T) {
        let (imp, data) = self.imp.close();
        (MidiInput { imp }, data)
    }
}

/// An object representing a single output port.
/// How the port is identified internally is backend-dependent.
/// If the backend allows it, port objects remain valid when
/// other ports in the system change (i.e. it is not just an index).
///
/// Use the `ports` method of a `MidiOutput` instance to obtain
/// available ports.
#[derive(Clone, PartialEq)]
pub struct MidiOutputPort {
    pub(crate) imp: MidiOutputPortImpl,
}

impl MidiOutputPort {
    /// Get a unique stable identifier for this port.
    /// This identifier must be treated as an opaque string.
    pub fn id(&self) -> String {
        self.imp.id()
    }
}

/// A collection of output ports.
pub type MidiOutputPorts = Vec<MidiOutputPort>;

/// An instance of `MidiOutput` is required for anything related to MIDI output.
/// Create one with `MidiOutput::new`.
pub struct MidiOutput {
    imp: MidiOutputImpl,
}

impl MidiOutput {
    /// Creates a new `MidiOutput` object that is required for any MIDI output functionality.
    pub fn new(client_name: &str) -> Result<Self, InitError> {
        MidiOutputImpl::new(client_name).map(|imp| MidiOutput { imp })
    }

    /// Get a collection of all MIDI output ports that *midir* can connect to.
    /// The resulting vector contains one object per port, which you can use to
    /// query metadata about the port or connect to it in order to send
    /// MIDI messages.
    ///
    /// When a [`subscribe_port_changes`](MidiOutput::subscribe_port_changes)
    /// subscription is active, reading the ports also refreshes the port list
    /// that changes are detected from.
    pub fn ports(&self) -> MidiOutputPorts {
        self.ports_and_refresh().0
    }

    /// Reads the ports and updates the change tracker, so that changes are noticed even when
    /// nobody subscribed.
    fn ports_and_refresh(&self) -> (MidiOutputPorts, Vec<PortEntry>) {
        let (ports, entries) = output_snapshot(&self.imp);
        watch::output().observe(entries.clone());
        (ports, entries)
    }

    /// Get the number of available MIDI output ports that *midir* can connect to.
    pub fn port_count(&self) -> usize {
        self.imp.port_count()
    }

    /// Subscribe to changes of the set of MIDI output ports.
    ///
    /// See [`MidiInput::subscribe_port_changes`] for the behavior in detail. The only
    /// difference is that this reports output ports.
    pub fn subscribe_port_changes<F>(&self, mut callback: F) -> PortChangeSubscription
    where
        F: FnMut(&[PortChange]) + Send + 'static,
    {
        let (_, entries) = output_snapshot(&self.imp);
        watch::output().subscribe(entries, Box::new(move |changes| callback(changes)))
    }

    /// Get the name of a specified MIDI output port.
    ///
    /// An error will be returned when the port is no longer valid
    /// (e.g. the respective device has been disconnected).
    pub fn port_name(&self, port: &MidiOutputPort) -> Result<String, PortInfoError> {
        self.imp.port_name(&port.imp)
    }

    /// Get a MIDI output port by its unique identifier.
    pub fn find_port_by_id(&self, id: &str) -> Option<MidiOutputPort> {
        self.ports().into_iter().find(|port| port.id() == id)
    }

    /// Connect to a specified MIDI output port in order to send messages.
    /// The connection will be kept open as long as the returned
    /// `MidiOutputConnection` is kept alive.
    ///
    /// The `port_name` is an additional name that will be assigned to the
    /// connection. It is only used by some backends.
    ///
    /// An error will be returned when the port is no longer valid
    /// (e.g. the respective device has been disconnected).
    pub fn connect(
        self,
        port: &MidiOutputPort,
        port_name: &str,
    ) -> Result<MidiOutputConnection, ConnectError<MidiOutput>> {
        let epoch = watch::output().epoch(&port.id());
        match self.imp.connect(&port.imp, port_name) {
            Ok(imp) => Ok(MidiOutputConnection {
                imp,
                id: port.id(),
                epoch,
                disconnected: false,
            }),
            Err(imp) => {
                let kind = imp.kind();
                Err(ConnectError::new(
                    kind,
                    MidiOutput {
                        imp: imp.into_inner(),
                    },
                ))
            }
        }
    }
}

impl MidiIO for MidiOutput {
    type Port = MidiOutputPort;

    fn ports(&self) -> MidiOutputPorts {
        MidiOutput::ports(self)
    }

    fn port_count(&self) -> usize {
        MidiOutput::port_count(self)
    }

    fn port_name(&self, port: &MidiOutputPort) -> Result<String, PortInfoError> {
        MidiOutput::port_name(self, port)
    }
}

#[cfg(unix)]
impl crate::ext::VirtualOutput for MidiOutput {
    fn create_virtual(
        self,
        port_name: &str,
    ) -> Result<MidiOutputConnection, ConnectError<MidiOutput>> {
        match self.imp.create_virtual(port_name) {
            Ok(imp) => Ok(MidiOutputConnection {
                imp,
                id: String::new(),
                epoch: 0,
                disconnected: false,
            }),
            Err(imp) => {
                let kind = imp.kind();
                Err(ConnectError::new(
                    kind,
                    MidiOutput {
                        imp: imp.into_inner(),
                    },
                ))
            }
        }
    }
}

/// Represents an open connection to a MIDI output port.
pub struct MidiOutputConnection {
    imp: MidiOutputConnectionImpl,
    /// The id of the port this connection was made to. Empty for virtual ports.
    id: String,
    /// The port's removal count at the time the connection was made.
    epoch: u64,
    /// Set once the port behind this connection is known to be gone.
    disconnected: bool,
}

impl MidiOutputConnection {
    /// Closes the connection. The returned value allows you to
    /// reuse the `MidiOutput` object, but it can be safely ignored.
    ///
    /// This works whether or not the port has been removed in the meantime.
    pub fn close(self) -> MidiOutput {
        MidiOutput {
            imp: self.imp.close(),
        }
    }

    /// Send a message to the port that this output connection is connected to.
    /// The message must be a valid MIDI message (see https://www.midi.org/specifications-old/item/table-1-summary-of-midi-message).
    ///
    /// If the port this connection was made to has been removed, this returns
    /// [`SendError::PortDisconnected`] and nothing is sent. A removed port does not come back
    /// into use with this connection even if a port with the same id shows up again; make a new
    /// connection instead. Renaming a port does not break its connections.
    pub fn send(&mut self, message: &[u8]) -> Result<(), SendError> {
        if self.disconnected || watch::output().removed_since(&self.id, self.epoch) {
            self.disconnected = true;
            return Err(SendError::PortDisconnected);
        }
        self.imp.send(message)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_trait_impls() {
        // make sure that all the structs implement `Send`
        fn is_send<T: Send>() {}
        is_send::<MidiInput>();
        is_send::<MidiOutput>();
        #[cfg(not(target_arch = "wasm32"))]
        {
            // The story around threading and `Send` on WASM is not clear yet
            // Tracking issue:      https://github.com/Boddlnagg/midir/issues/49
            // Prev. discussion:    https://github.com/Boddlnagg/midir/pull/47
            is_send::<MidiInputPort>();
            is_send::<MidiInputConnection<()>>();
            is_send::<MidiOutputPort>();
            is_send::<MidiOutputConnection>();
        }

        // make sure that Midi port structs implement `PartialEq`
        fn is_partial_eq<T: PartialEq>() {}
        is_partial_eq::<MidiInputPortImpl>();
        is_partial_eq::<MidiOutputPortImpl>();

        is_partial_eq::<MidiInputPort>();
        is_partial_eq::<MidiOutputPort>();
    }
}
