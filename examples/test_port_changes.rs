//! Prints the port list, then reports ports being added, removed or renamed until you stop it.
//!
//! Plug or unplug a MIDI device, or rename a port in your OS, while this runs. On Windows MIDI
//! Services (`--features winmidi2`) and on backends that keep their own port list, changes can
//! show up on their own. On every backend, reading the port list also checks for changes, so the
//! example reads it once a second.
//!
//! Press Ctrl+C to stop.

use std::error::Error;
use std::thread::sleep;
use std::time::Duration;

use midir::{MidiInput, MidiOutput, PortChange};

fn describe(change: &PortChange) -> String {
    let what = if change.kind.is_added() {
        "added"
    } else if change.kind.is_removed() {
        "removed"
    } else {
        "renamed"
    };
    format!("{what}: {} (id \"{}\")", change.name, change.id)
}

fn main() {
    env_logger::init();
    if let Err(err) = run() {
        println!("Error: {err}");
    }
}

fn run() -> Result<(), Box<dyn Error>> {
    let midi_in = MidiInput::new("midir port change input")?;
    let midi_out = MidiOutput::new("midir port change output")?;

    let _input_subscription = midi_in.subscribe_port_changes(|changes| {
        for change in changes {
            println!("input  {}", describe(change));
        }
    });
    let _output_subscription = midi_out.subscribe_port_changes(|changes| {
        for change in changes {
            println!("output {}", describe(change));
        }
    });

    println!("Watching for port changes. Press Ctrl+C to stop.");
    loop {
        // Reading the list is what lets every backend notice changes.
        let _ = midi_in.ports();
        let _ = midi_out.ports();
        sleep(Duration::from_secs(1));
    }
}
