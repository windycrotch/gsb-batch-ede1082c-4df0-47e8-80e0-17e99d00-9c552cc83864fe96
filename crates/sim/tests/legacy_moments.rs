//! Locally constructed older- and newer-recorder replays, pinned against the
//! rule that an older replay's moment flags and the cursor-guided
//! reattribution settle in ONE attribution:
//!
//!  * a note is only handed a hit when the cursor covered it in a flagged
//!    moment (never a note the cursor was elsewhere for);
//!  * the hand-out stops at the header's hit count (its ceiling) and at the
//!    notes there are, reporting the shortfall otherwise;
//!  * the hand-out is applied to what reattribution left unhit, not to what
//!    the timing walk alone left unhit;
//!  * the newer one-frame-per-hit recorder is never inflated by the hand-out;
//!  * repeated attribution of the same replay is identical.
//!
//! No file is needed: every sample is a `Replay` value built in memory. The
//! project's no-writer rule holds: nothing here turns a replay into bytes.

use rhythia_formats::map::{Map, MapMeta, Note};
use rhythia_formats::rhr::{Frame, Origin, Replay, V_BEATMAP_HASH, V_FAIL_TIME};
use rhythia_sim::hitreg::{self, MatchOutcome};
use rhythia_sim::integrity;

/// A note on the 3x3 grid (cells 0..2, row 0 on top), as the map stores it.
fn note_at(time_ms: i64, x: f32, y: f32) -> Note {
    Note { time_ms, x, y }
}

fn map_of(notes: &[Note]) -> Map {
    Map {
        meta: MapMeta {
            legacy_id: "locally_built".into(),
            ..Default::default()
        },
        notes: notes.to_vec(),
        ..Default::default()
    }
}

/// A flagged moment: the client marked this frame for one or more hits.
fn flag(ms: f64, x: f32, y: f32) -> Frame {
    Frame {
        ms,
        x,
        y,
        health: 1.0,
        hit: true,
    }
}

/// A passed 1.00x `.rhr` of the given file version with `hits` in its
/// header and the given frames. `accuracy` is filled to match the header.
fn run(version: i32, hits: i32, misses: i32, frames: Vec<Frame>) -> Replay {
    let attempted = (hits + misses).max(1) as f32;
    Replay {
        version,
        timestamp_ticks: 0,
        player_name: "local".into(),
        legacy_map_id: "locally_built".into(),
        map_id: 0,
        start_from_ms: 0,
        mode: "online_profile".into(),
        passed: true,
        mods: "[]".into(),
        spin: false,
        speed: 1.0,
        total_score: 0,
        accuracy_pct: hits as f32 / attempted * 100.0,
        hits,
        misses,
        points: 0.0,
        fail_time_ms: -1,
        beatmap_hash: String::new(),
        pitch_lock: false,
        frames,
        trailing_bytes: 0,
        origin: Origin::Rhr,
    }
}

const OLDER: i32 = V_FAIL_TIME;
const NEWER: i32 = V_BEATMAP_HASH;

fn verdicts(outcome: &MatchOutcome) -> Vec<bool> {
    outcome.results.iter().map(|r| r.hit).collect()
}

fn shape(outcome: &MatchOutcome) -> Vec<(bool, Option<f64>)> {
    outcome.results.iter().map(|r| (r.hit, r.hit_ms)).collect()
}

/// The three-note / two-flag arrangement the hand-out tests share: notes A
/// (left, 1000), B (right, 1005) and C (left, 1010); flagged moments at
/// 1008 (cursor right) and 1012 (cursor left).
fn three_notes_two_moments() -> ([Note; 3], Vec<Frame>) {
    (
        [
            note_at(1000, 0.0, 1.0), // A, world (-1, 0)
            note_at(1005, 2.0, 1.0), // B, world (1, 0)
            note_at(1010, 0.0, 1.0), // C, world (-1, 0)
        ],
        vec![
            flag(1008.0, 1.0, 0.0),  // cursor on the right (B)
            flag(1012.0, -1.0, 0.0), // cursor on the left (A / C)
        ],
    )
}

// ---- supplement after reattribution -----------------------------------

#[test]
fn a_moment_left_unhit_by_reattribution_is_filled_from_the_other_moment() {
    let (notes, frames) = three_notes_two_moments();
    // The header names three hits for two moments.
    let outcome = hitreg::judge(&run(OLDER, 3, 0, frames.clone()), &notes);
    assert_eq!(verdicts(&outcome), [true, true, true], "all three notes hit");
    assert_eq!(outcome.derived_hits(), 3);
    // Reattribution follows the cursor: the right moment (1008) went to B
    // and the left moment (1012) to C, leaving A unhit. The hand-out then
    // fills A from a moment whose cursor also covered it — a moment, not a
    // frame of its own.
    assert_eq!(outcome.results[1].hit_ms, Some(1008.0), "B took the right moment");
    assert_eq!(outcome.results[2].hit_ms, Some(1012.0), "C took the left moment");
    assert_eq!(outcome.results[0].hit_ms, Some(1012.0), "A filled from a moment covering it");

    // Timing plus reattribution WITHOUT the header ceiling cannot fill A:
    // reattribution still moves both flags onto the covered notes and
    // leaves A a miss. Only the hand-out (which needs the header) fills it.
    let timing = hitreg::match_hits(
        &notes,
        &frames,
        hitreg::hit_window_ms(&run(OLDER, 3, 0, vec![])),
    );
    assert_eq!(
        verdicts(&timing),
        [false, true, true],
        "without the header, A stays a miss"
    );
}

// ---- supplement cap ---------------------------------------------------

#[test]
fn the_hand_out_never_exceeds_the_header_minus_the_flagged_hits() {
    // Three notes stacked in one cell under one flagged moment. The header
    // names two hits: the flag's own note plus one taken along. The third
    // stays short — the header is the ceiling.
    let notes = [
        note_at(1000, 1.0, 1.0),
        note_at(1005, 1.0, 1.0),
        note_at(1008, 1.0, 1.0),
    ];
    let frames = vec![flag(1010.0, 0.0, 0.0)];
    let two = hitreg::judge(&run(OLDER, 2, 0, frames.clone()), &notes);
    assert_eq!(two.derived_hits(), 2, "the header's two hits, no more");
    // A header naming only the flag's own hit keeps the other two missed.
    let one = hitreg::judge(&run(OLDER, 1, 0, frames.clone()), &notes);
    assert_eq!(one.derived_hits(), 1);
    // Three hits, three notes: all coverable, all taken.
    let three = hitreg::judge(&run(OLDER, 3, 0, frames.clone()), &notes);
    assert_eq!(three.derived_hits(), 3);
    // A forged header above the note count cannot conjure more hits.
    let forged = hitreg::judge(&run(OLDER, 9, 0, frames), &notes);
    assert_eq!(forged.derived_hits(), 3, "no more hits than notes");
}

// ---- cursor not covering ----------------------------------------------

#[test]
fn a_note_the_cursor_was_elsewhere_for_is_never_handed_a_hit() {
    // Two notes far apart; the one flagged moment's cursor sits on the
    // left note only. The header names two hits, but the right note was
    // never under the cursor, so it stays a miss and the shortfall stands.
    let notes = [
        note_at(1000, 0.0, 1.0), // left
        note_at(1005, 2.0, 1.0), // right
    ];
    let frames = vec![flag(1010.0, -1.0, 0.0)]; // cursor on the left
    let outcome = hitreg::judge(&run(OLDER, 2, 0, frames), &notes);
    assert_eq!(verdicts(&outcome), [true, false]);
    assert_eq!(outcome.derived_hits(), 1, "the header's second hit cannot be met");
}

// ---- the newer recorder is never inflated -----------------------------

#[test]
fn a_newer_recording_keeps_one_frame_per_hit_no_matter_the_header() {
    let notes = [
        note_at(1000, 0.0, 1.0),
        note_at(1005, 2.0, 1.0),
        note_at(1010, 0.0, 1.0),
    ];
    // The very frames that fill a third hit in an OLDER run only add the
    // flagged hits in a newer run.
    let (_, frames) = three_notes_two_moments();
    let older = hitreg::judge(&run(OLDER, 3, 0, frames.clone()), &notes);
    assert_eq!(older.derived_hits(), 3);
    let newer = hitreg::judge(&run(NEWER, 3, 0, frames), &notes);
    assert_eq!(
        newer.derived_hits(),
        2,
        "one frame per hit: two flags, two hits"
    );
}

// ---- repeated attribution is stable -----------------------------------

#[test]
fn repeated_attribution_of_the_same_replay_is_identical() {
    let (notes, frames) = three_notes_two_moments();
    let replay = run(OLDER, 3, 0, frames);
    let first = hitreg::judge(&replay, &notes);
    let again = hitreg::judge(&replay, &notes);
    let third = hitreg::judge(&replay, &notes);
    assert_eq!(shape(&first), shape(&again));
    assert_eq!(shape(&first), shape(&third));
    assert_eq!(first.orphan_flags, again.orphan_flags);
}

// ---- integrity agrees with a met header, reports a real shortfall -----

#[test]
fn a_met_header_is_consistent_and_a_shortfall_is_not_silently_passed() {
    // All three coverable notes are handed their hits: the header matches
    // the derived totals, so the run verifies.
    let (notes, frames) = three_notes_two_moments();
    let map = map_of(&notes);
    let met = run(OLDER, 3, 0, frames.clone());
    let report = integrity::verify_replay(&met, &map);
    assert!(report.consistent(), "{:?}", report.failed_checks().collect::<Vec<_>>());
    assert_eq!((report.derived_hits, report.derived_misses), (3, 0));

    // The cursor covers only the left; the right note cannot be met, so
    // the shortfall is reported rather than passed.
    let short_notes = [note_at(1000, 0.0, 1.0), note_at(1005, 2.0, 1.0)];
    let short_map = map_of(&short_notes);
    let short = run(OLDER, 2, 0, vec![flag(1010.0, -1.0, 0.0)]);
    let short_report = integrity::verify_replay(&short, &short_map);
    assert!(!short_report.consistent(), "a real shortfall must not pass");
    assert_eq!(short_report.derived_hits, 1);
    assert!(short_report
        .failed_checks()
        .any(|c| c.name == "matched hits == header hits"));
}

// ---- header speed that is absurd keeps the window finite --------------

#[test]
fn an_absurd_header_speed_keeps_the_window_finite_and_the_result_bounded() {
    let (notes, frames) = three_notes_two_moments();
    for speed in [f32::INFINITY, 1.0e9, -2.0, 0.0, f32::NAN] {
        let mut replay = run(OLDER, 3, 0, frames.clone());
        replay.speed = speed;
        let window = hitreg::hit_window_ms(&replay);
        assert!(window.is_finite() && window > 0.0, "speed {speed}: {window}");
        let outcome = hitreg::judge(&replay, &notes);
        assert!(outcome.derived_hits() <= notes.len() as u32, "speed {speed}");
    }
}
