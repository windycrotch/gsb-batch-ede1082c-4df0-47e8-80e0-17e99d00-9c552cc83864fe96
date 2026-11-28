//! A fake backend that does nothing but remember a port list.
//!
//! It is compiled only for the crate's own tests (on targets that have threads), and makes it
//! possible to drive port additions, removals and renames through the public midir API without
//! any MIDI hardware. The port list lives in a process-wide registry that the test helpers in
//! [`test_support`] can change.
//!
//! A connection remembers the *incarnation* of the port it was made for. Removing a port ends
//! that incarnation; adding a port with the same id later starts a new one. Sending on a
//! connection whose incarnation has ended fails, even while a port with the same id exists
//! again. This is the behavior a real device shows when it is unplugged and plugged back in.

use std::collections::HashMap;
use std::sync::{Mutex, OnceLock};

use crate::errors::*;
use crate::Ignore;

/// Which direction of port a registry operation applies to.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub(crate) enum Flow {
    Input,
    Output,
}

#[derive(Debug)]
struct Port {
    name: String,
    /// Distinguishes this appearance of the port from an earlier one with the same id.
    generation: u64,
    alive: bool,
}

#[derive(Default)]
struct Registry {
    input: HashMap<String, Port>,
    output: HashMap<String, Port>,
    /// The bytes of every message sent, in order, as `(port id, message)`.
    sent: Vec<(String, Vec<u8>)>,
    next_generation: u64,
}

impl Registry {
    fn map(&mut self, flow: Flow) -> &mut HashMap<String, Port> {
        match flow {
            Flow::Input => &mut self.input,
            Flow::Output => &mut self.output,
        }
    }

    fn map_ref(&self, flow: Flow) -> &HashMap<String, Port> {
        match flow {
            Flow::Input => &self.input,
            Flow::Output => &self.output,
        }
    }

    /// Ports that are currently present, in an unspecified but stable-for-one-call order.
    fn alive(&self, flow: Flow) -> Vec<(String, String)> {
        let mut ports: Vec<(String, String)> = self
            .map_ref(flow)
            .iter()
            .filter(|(_, port)| port.alive)
            .map(|(id, port)| (id.clone(), port.name.clone()))
            .collect();
        ports.sort_by(|a, b| a.0.cmp(&b.0));
        ports
    }
}

static REGISTRY: OnceLock<Mutex<Registry>> = OnceLock::new();

fn registry() -> std::sync::MutexGuard<'static, Registry> {
    REGISTRY
        .get_or_init(|| Mutex::new(Registry::default()))
        .lock()
        .unwrap_or_else(|e| e.into_inner())
}

/// Test-only helpers to change the fake port list and inspect what was sent.
#[cfg(test)]
pub(crate) mod test_support {
    use super::*;

    /// Removes every port and forgets every sent message. Also resets generations.
    pub(crate) fn reset() {
        let mut reg = registry();
        *reg = Registry {
            input: HashMap::new(),
            output: HashMap::new(),
            sent: Vec::new(),
            next_generation: 1,
        };
    }

    /// Adds a port, or renames it if it is already present.
    pub(crate) fn add_port(flow: Flow, id: &str, name: &str) {
        let mut reg = registry();
        let present_and_alive = reg
            .map_ref(flow)
            .get(id)
            .map(|port| port.alive)
            .unwrap_or(false);
        if present_and_alive {
            if let Some(port) = reg.map(flow).get_mut(id) {
                port.name = name.to_string();
            }
            return;
        }
        let generation = reg.next_generation;
        reg.next_generation = generation + 1;
        reg.map(flow).insert(
            id.to_string(),
            Port {
                name: name.to_string(),
                generation,
                alive: true,
            },
        );
    }

    /// Removes a port. The id stays known, so a later add starts a new incarnation.
    pub(crate) fn remove_port(flow: Flow, id: &str) {
        let mut reg = registry();
        if let Some(port) = reg.map(flow).get_mut(id) {
            port.alive = false;
        }
    }

    /// Renames a port that is present.
    pub(crate) fn rename_port(flow: Flow, id: &str, name: &str) {
        let mut reg = registry();
        if let Some(port) = reg.map(flow).get_mut(id) {
            if port.alive {
                port.name = name.to_string();
            }
        }
    }

    /// The messages sent on any output port, as `(port id, message)`.
    pub(crate) fn sent() -> Vec<(String, Vec<u8>)> {
        registry().sent.clone()
    }
}

fn ports_of(flow: Flow) -> Vec<(String, String)> {
    registry().alive(flow)
}

fn port_name_of(flow: Flow, id: &str) -> Result<String, PortInfoError> {
    let reg = registry();
    reg.map_ref(flow)
        .get(id)
        .filter(|port| port.alive)
        .map(|port| port.name.clone())
        .ok_or(PortInfoError::InvalidPort)
}

/// (`flow`, id) of a port that is present, and its current generation.
fn live_generation(flow: Flow, id: &str) -> Option<u64> {
    registry()
        .map_ref(flow)
        .get(id)
        .filter(|port| port.alive)
        .map(|port| port.generation)
}

/// Whether a connection made for `generation` still refers to the live port.
fn still_alive(flow: Flow, id: &str, generation: u64) -> bool {
    registry()
        .map_ref(flow)
        .get(id)
        .map(|port| port.alive && port.generation == generation)
        .unwrap_or(false)
}

#[allow(dead_code)]
fn new_virtual(flow: Flow, name: &str) -> (String, u64) {
    // A unique id per virtual port, so several virtual ports can exist at once.
    let mut reg = registry();
    let generation = reg.next_generation;
    reg.next_generation = generation + 1;
    let id = format!("virtual:{}:{}", name, generation);
    reg.map(flow).insert(
        id.clone(),
        Port {
            name: name.to_string(),
            generation,
            alive: true,
        },
    );
    (id, generation)
}

// ---------------------------------------------------------------------------------------------
// Input
// ---------------------------------------------------------------------------------------------

#[derive(Clone, PartialEq, Eq, Debug)]
pub struct MidiInputPort {
    id: String,
}

impl MidiInputPort {
    pub fn id(&self) -> String {
        self.id.clone()
    }
}

pub struct MidiInput {
    ignore_flags: Ignore,
}

impl MidiInput {
    pub fn new(_client_name: &str) -> Result<Self, InitError> {
        Ok(MidiInput {
            ignore_flags: Ignore::None,
        })
    }

    pub fn ignore(&mut self, flags: Ignore) {
        self.ignore_flags = flags;
    }

    pub(crate) fn ports_internal(&self) -> Vec<crate::common::MidiInputPort> {
        ports_of(Flow::Input)
            .into_iter()
            .map(|(id, _)| crate::common::MidiInputPort {
                imp: MidiInputPort { id },
            })
            .collect()
    }

    pub fn port_count(&self) -> usize {
        ports_of(Flow::Input).len()
    }

    pub fn port_name(&self, port: &MidiInputPort) -> Result<String, PortInfoError> {
        port_name_of(Flow::Input, &port.id)
    }

    pub fn connect<F, T: Send>(
        self,
        port: &MidiInputPort,
        _port_name: &str,
        callback: F,
        data: T,
    ) -> Result<MidiInputConnection<T>, ConnectError<MidiInput>>
    where
        F: FnMut(u64, &[u8], &mut T) + Send + 'static,
    {
        let generation = match live_generation(Flow::Input, &port.id) {
            Some(generation) => generation,
            None => return Err(ConnectError::new(ConnectErrorKind::InvalidPort, self)),
        };
        Ok(MidiInputConnection {
            id: port.id.clone(),
            generation,
            ignore_flags: self.ignore_flags,
            message: crate::MidiMessage::new(),
            callback: Box::new(callback),
            user_data: Some(data),
        })
    }

    #[allow(dead_code)]
    pub fn create_virtual<F, T: Send>(
        self,
        port_name: &str,
        callback: F,
        data: T,
    ) -> Result<MidiInputConnection<T>, ConnectError<Self>>
    where
        F: FnMut(u64, &[u8], &mut T) + Send + 'static,
    {
        let (id, generation) = new_virtual(Flow::Input, port_name);
        Ok(MidiInputConnection {
            id,
            generation,
            ignore_flags: self.ignore_flags,
            message: crate::MidiMessage::new(),
            callback: Box::new(callback),
            user_data: Some(data),
        })
    }
}

type InputCallback<T> = Box<dyn FnMut(u64, &[u8], &mut T) + Send + 'static>;

pub struct MidiInputConnection<T> {
    id: String,
    generation: u64,
    ignore_flags: Ignore,
    message: crate::MidiMessage,
    callback: InputCallback<T>,
    user_data: Option<T>,
}

impl<T> MidiInputConnection<T> {
    /// Whether the port of this connection is still the one it was made for.
    #[allow(dead_code)]
    pub(crate) fn is_connected(&self) -> bool {
        still_alive(Flow::Input, &self.id, self.generation)
    }

    /// Delivers one message to the user callback, stamping it like a backend would.
    #[allow(dead_code)]
    pub(crate) fn deliver(&mut self, timestamp: u64, bytes: &[u8]) {
        self.message.timestamp = timestamp;
        self.message.bytes.clear();
        self.message.bytes.extend_from_slice(bytes);
        let (message, user_data) = (&self.message, &mut self.user_data);
        if let Some(user_data) = user_data.as_mut() {
            (self.callback)(message.timestamp, &message.bytes, user_data);
        }
    }

    pub fn close(self) -> (MidiInput, T) {
        (
            MidiInput {
                ignore_flags: self.ignore_flags,
            },
            self.user_data.expect("user data is only taken once"),
        )
    }
}

// ---------------------------------------------------------------------------------------------
// Output
// ---------------------------------------------------------------------------------------------

#[derive(Clone, PartialEq, Eq, Debug)]
pub struct MidiOutputPort {
    id: String,
}

impl MidiOutputPort {
    pub fn id(&self) -> String {
        self.id.clone()
    }
}

pub struct MidiOutput;

impl MidiOutput {
    pub fn new(_client_name: &str) -> Result<Self, InitError> {
        Ok(MidiOutput)
    }

    pub(crate) fn ports_internal(&self) -> Vec<crate::common::MidiOutputPort> {
        ports_of(Flow::Output)
            .into_iter()
            .map(|(id, _)| crate::common::MidiOutputPort {
                imp: MidiOutputPort { id },
            })
            .collect()
    }

    pub fn port_count(&self) -> usize {
        ports_of(Flow::Output).len()
    }

    pub fn port_name(&self, port: &MidiOutputPort) -> Result<String, PortInfoError> {
        port_name_of(Flow::Output, &port.id)
    }

    pub fn connect(
        self,
        port: &MidiOutputPort,
        _port_name: &str,
    ) -> Result<MidiOutputConnection, ConnectError<MidiOutput>> {
        let generation = match live_generation(Flow::Output, &port.id) {
            Some(generation) => generation,
            None => return Err(ConnectError::new(ConnectErrorKind::InvalidPort, self)),
        };
        Ok(MidiOutputConnection {
            id: port.id.clone(),
            generation,
        })
    }

    #[allow(dead_code)]
    pub fn create_virtual(
        self,
        port_name: &str,
    ) -> Result<MidiOutputConnection, ConnectError<Self>> {
        let (id, generation) = new_virtual(Flow::Output, port_name);
        Ok(MidiOutputConnection { id, generation })
    }
}

pub struct MidiOutputConnection {
    id: String,
    generation: u64,
}

impl MidiOutputConnection {
    /// Whether the port of this connection is still the one it was made for.
    #[allow(dead_code)]
    pub(crate) fn is_connected(&self) -> bool {
        still_alive(Flow::Output, &self.id, self.generation)
    }

    pub fn close(self) -> MidiOutput {
        MidiOutput
    }

    pub fn send(&mut self, message: &[u8]) -> Result<(), SendError> {
        if !still_alive(Flow::Output, &self.id, self.generation) {
            return Err(SendError::PortDisconnected);
        }
        registry().sent.push((self.id.clone(), message.to_vec()));
        Ok(())
    }
}
