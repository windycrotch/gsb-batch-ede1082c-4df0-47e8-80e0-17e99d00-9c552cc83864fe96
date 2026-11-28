// This module is not public

// TODO: improve feature selection (make sure that there is always exactly one implementation, or enable dynamic backend selection)
// TODO: allow to disable build dependency on ALSA

// The crate's own tests use a fake backend instead of a real one, so that they can drive port
// additions, removals and renames without MIDI hardware or a platform-specific backend. This
// only applies on targets with threads; with `wasm32` the real backend is used, because the
// test support relies on `Mutex` and background threads.
#[cfg(all(test, not(target_arch = "wasm32")))]
mod dummy;
#[cfg(all(test, not(target_arch = "wasm32")))]
pub(crate) use self::dummy::test_support;
#[cfg(all(test, not(target_arch = "wasm32")))]
pub use self::dummy::*;

// Every real backend is left out exactly when the fake backend is used.

#[cfg(all(
    not(all(test, not(target_arch = "wasm32"))),
    target_os = "windows",
    feature = "winmidi2",
    feature = "winrt"
))]
compile_error!(
    "The `winmidi2` and `winrt` features cannot be used together. Pick one Windows backend."
);

#[cfg(all(
    not(all(test, not(target_arch = "wasm32"))),
    target_os = "windows",
    feature = "winmidi2",
    not(any(
        target_arch = "x86_64",
        target_arch = "aarch64",
        target_arch = "arm64ec"
    ))
))]
compile_error!("The `winmidi2` feature needs a 64-bit target (x86_64, aarch64 or arm64ec). The Windows MIDI Services API is only available to 64-bit apps.");

#[cfg(all(
    not(all(test, not(target_arch = "wasm32"))),
    target_os = "windows",
    not(feature = "winrt"),
    not(feature = "winmidi2")
))]
mod winmm;
#[cfg(all(
    not(all(test, not(target_arch = "wasm32"))),
    target_os = "windows",
    not(feature = "winrt"),
    not(feature = "winmidi2")
))]
pub use self::winmm::*;

#[cfg(all(
    not(all(test, not(target_arch = "wasm32"))),
    target_os = "windows",
    feature = "winrt",
    not(feature = "winmidi2")
))]
mod winrt;
#[cfg(all(
    not(all(test, not(target_arch = "wasm32"))),
    target_os = "windows",
    feature = "winrt",
    not(feature = "winmidi2")
))]
pub use self::winrt::*;

#[cfg(all(
    not(all(test, not(target_arch = "wasm32"))),
    target_os = "windows",
    feature = "winmidi2",
    not(feature = "winrt")
))]
mod winmidi2;
#[cfg(all(
    not(all(test, not(target_arch = "wasm32"))),
    target_os = "windows",
    feature = "winmidi2",
    not(feature = "winrt")
))]
pub use self::winmidi2::*;

#[cfg(all(
    not(all(test, not(target_arch = "wasm32"))),
    target_os = "macos",
    not(feature = "jack")
))]
mod coremidi;
#[cfg(all(
    not(all(test, not(target_arch = "wasm32"))),
    target_os = "macos",
    not(feature = "jack")
))]
pub use self::coremidi::*;

#[cfg(all(
    not(all(test, not(target_arch = "wasm32"))),
    target_os = "ios",
    not(feature = "jack")
))]
mod coremidi;
#[cfg(all(
    not(all(test, not(target_arch = "wasm32"))),
    target_os = "ios",
    not(feature = "jack")
))]
pub use self::coremidi::*;

#[cfg(all(
    not(all(test, not(target_arch = "wasm32"))),
    target_os = "linux",
    not(feature = "jack")
))]
mod alsa;
#[cfg(all(
    not(all(test, not(target_arch = "wasm32"))),
    target_os = "linux",
    not(feature = "jack")
))]
pub use self::alsa::*;

#[cfg(all(
    not(all(test, not(target_arch = "wasm32"))),
    feature = "jack",
    not(target_os = "windows")
))]
mod jack;
#[cfg(all(
    not(all(test, not(target_arch = "wasm32"))),
    feature = "jack",
    not(target_os = "windows")
))]
pub use self::jack::*;

#[cfg(all(not(all(test, not(target_arch = "wasm32"))), target_arch = "wasm32"))]
mod webmidi;
#[cfg(all(not(all(test, not(target_arch = "wasm32"))), target_arch = "wasm32"))]
pub use self::webmidi::*;

#[cfg(all(not(all(test, not(target_arch = "wasm32"))), target_os = "android"))]
mod android;
#[cfg(all(not(all(test, not(target_arch = "wasm32"))), target_os = "android"))]
pub use self::android::*;
