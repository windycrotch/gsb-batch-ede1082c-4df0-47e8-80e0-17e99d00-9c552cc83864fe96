//! Damaged-region painting on the real `Painter` / `EguiCanvas` path.
//!
//! A `damage` rect must confine both halves of a frame — the texture uploads and
//! the primitive drawing — and a paint must hand the canvas back with the clip
//! and blend mode the caller had. These run SDL2's software renderer into a
//! window (driven by the `dummy` video backend), so they need no display.

#![cfg(feature = "canvas-backend")]

use egui::epaint::{ClippedPrimitive, ImageDelta, Mesh, Primitive, Vertex};
use egui::{pos2, Color32, ColorImage, Rect, TextureId, TextureOptions};
use egui_sdl2::canvas::Painter;
use sdl2::pixels::{Color, PixelFormatEnum};
use sdl2::rect::Rect as SRect;
use sdl2::render::{BlendMode, ClippingRect, WindowCanvas};
use std::sync::Mutex;

/// SDL2 may be initialized from one thread at a time; `cargo test` runs test
/// functions in parallel threads, so serialize the SDL-owned parts of each test.
static SDL_LOCK: Mutex<()> = Mutex::new(());

const SIZE: u32 = 32;
/// The background the canvas is cleared to before each paint.
const BACKDROP: [u8; 4] = [1, 2, 3, 255];

const RED: Color32 = Color32::from_rgb(200, 40, 40);
const GREEN: Color32 = Color32::from_rgb(10, 220, 10);
const BLUE: Color32 = Color32::from_rgb(20, 60, 220);

/// A fresh software canvas, cleared to a non-black backdrop so "nothing was
/// drawn here" can be told apart from "black was drawn here".
fn canvas() -> (sdl2::Sdl, WindowCanvas) {
    std::env::set_var("SDL_VIDEODRIVER", "dummy");
    let sdl = sdl2::init().expect("SDL init");
    let video = sdl.video().expect("video subsystem");
    let window = video
        .window("damage-test", SIZE, SIZE)
        .hidden()
        .build()
        .expect("a dummy window");
    let mut canvas = window
        .into_canvas()
        .software()
        .build()
        .expect("SDL's software renderer");
    canvas.set_draw_color(Color::RGB(BACKDROP[0], BACKDROP[1], BACKDROP[2]));
    canvas.clear();
    (sdl, canvas)
}

fn screen() -> Rect {
    Rect::from_min_max(pos2(0.0, 0.0), pos2(SIZE as f32, SIZE as f32))
}

/// A single-colour quad filling `rect`; untextured when `uv` is degenerate (the
/// painter treats a zero-area uv as a plain fill).
fn quad(rect: Rect, color: Color32, uv: Rect) -> Mesh {
    let mut mesh = Mesh::with_texture(TextureId::Managed(u64::MAX));
    let v = |x: f32, y: f32, u: f32, w: f32| Vertex {
        pos: pos2(x, y),
        uv: pos2(u, w),
        color,
    };
    mesh.vertices = vec![
        v(rect.min.x, rect.min.y, uv.min.x, uv.min.y),
        v(rect.max.x, rect.min.y, uv.max.x, uv.min.y),
        v(rect.max.x, rect.max.y, uv.max.x, uv.max.y),
        v(rect.min.x, rect.max.y, uv.min.x, uv.max.y),
    ];
    mesh.indices = vec![0, 1, 2, 0, 2, 3];
    mesh
}

/// One untextured, single-colour quad primitive filling `rect`.
fn primitive(rect: Rect, color: Color32, clip: Rect) -> ClippedPrimitive {
    ClippedPrimitive {
        clip_rect: clip,
        primitive: Primitive::Mesh(quad(rect, color, Rect::NOTHING)),
    }
}

/// A quad filling `rect` that samples the whole of texture `id` (uv 0..1).
fn textured_quad(rect: Rect, id: TextureId) -> Mesh {
    let uv = Rect::from_min_max(pos2(0.0, 0.0), pos2(1.0, 1.0));
    let mut mesh = quad(rect, Color32::WHITE, uv);
    mesh.texture_id = id;
    mesh
}

/// The RGBA of the pixel at `(x, y)` of a canvas in [`PixelFormatEnum::ABGR8888`]
/// (the little-endian default format, so bytes come back R, G, B, A).
fn pixel(canvas: &WindowCanvas, x: u32, y: u32) -> [u8; 4] {
    let all = canvas
        .read_pixels(None, PixelFormatEnum::ABGR8888)
        .expect("read back the frame");
    let at = ((y * SIZE + x) * 4) as usize;
    all[at..at + 4].try_into().expect("four bytes")
}

/// Paint `primitives` with `damage`, returning the canvas for inspection.
fn paint(
    painter: &mut Painter,
    canvas: &mut WindowCanvas,
    primitives: Vec<ClippedPrimitive>,
    damage: Option<SRect>,
) {
    let mut textures = egui::TexturesDelta::default();
    painter
        .paint_and_update_textures_within(canvas, 1.0, &mut textures, primitives, damage)
        .expect("painting into the software canvas");
}

fn solid(w: usize, h: usize, color: Color32) -> ColorImage {
    ColorImage::new([w, h], vec![color; w * h])
}

/// A2: a primitive crossing the damage edge is clipped to it, one entirely
/// outside it paints nothing, and the pixels on either side hold.
#[test]
fn crossing_primitives_are_clipped_and_outside_ones_dropped() {
    let _guard = SDL_LOCK.lock().unwrap_or_else(|e| e.into_inner());
    let (_sdl, mut canvas) = canvas();
    let mut painter = Painter::with_format(&canvas, PixelFormatEnum::ABGR8888);

    let damage = SRect::new(16, 0, 16, SIZE);
    let crossing = primitive(screen(), RED, screen());
    // Entirely left of the damage; if drawn it would paint over the backdrop.
    let outside = primitive(
        Rect::from_min_max(pos2(0.0, 0.0), pos2(16.0, 16.0)),
        GREEN,
        screen(),
    );
    paint(
        &mut painter,
        &mut canvas,
        vec![crossing, outside],
        Some(damage),
    );

    assert_eq!(
        pixel(&canvas, 24, 8),
        [200, 40, 40, 255],
        "the part inside damage must be drawn"
    );
    assert_eq!(
        pixel(&canvas, 8, 8),
        BACKDROP,
        "the part past the damage edge, and the outside mesh, must not draw"
    );

    painter.destroy();
}

/// A1: a texture patch whose rect lies entirely outside `damage`, with no mesh
/// inside `damage` sampling that texture, is not written — the texture keeps
/// the pixels the earlier full upload gave it.
#[test]
fn texture_deltas_outside_damage_are_not_uploaded() {
    let _guard = SDL_LOCK.lock().unwrap_or_else(|e| e.into_inner());
    let (_sdl, mut canvas) = canvas();
    let mut painter = Painter::with_format(&canvas, PixelFormatEnum::ABGR8888);
    let id = TextureId::Managed(5);

    // Frame 1: a full 32x32 red upload, no damage, so it lands.
    let mut frame = egui::TexturesDelta::default();
    frame.push(
        id,
        ImageDelta::full(solid(32, 32, RED), TextureOptions::NEAREST),
    );
    painter
        .paint_and_update_textures_within(&mut canvas, 1.0, &mut frame, Vec::new(), None)
        .unwrap();

    // Frame 2: a green patch at texel (24, 24), entirely right/below a damage
    // rect in the top-left corner, and nothing drawn to sample it there.
    let mut frame = egui::TexturesDelta::default();
    frame.push(
        id,
        ImageDelta::partial([24, 24], solid(4, 4, GREEN), TextureOptions::NEAREST),
    );
    painter
        .paint_and_update_textures_within(
            &mut canvas,
            1.0,
            &mut frame,
            Vec::new(),
            Some(SRect::new(0, 0, 8, 8)),
        )
        .unwrap();

    // Frame 3: a full frame drawing the whole texture 1:1, with no new uploads.
    // If the patch had been applied, pixel (24, 24) would now be green.
    let tex = ClippedPrimitive {
        clip_rect: screen(),
        primitive: Primitive::Mesh(textured_quad(screen(), id)),
    };
    paint(&mut painter, &mut canvas, vec![tex], None);

    assert_eq!(
        pixel(&canvas, 24, 24),
        [200, 40, 40, 255],
        "the skipped patch must not have written green into the texture"
    );
    assert_eq!(
        pixel(&canvas, 4, 4),
        [200, 40, 40, 255],
        "the texture's original pixels must still be there"
    );

    painter.destroy();
}

/// A3: the caller's clip and blend mode survive a paint that draws something.
#[test]
fn clip_and_blend_are_restored_after_drawing() {
    let _guard = SDL_LOCK.lock().unwrap_or_else(|e| e.into_inner());
    let (_sdl, mut canvas) = canvas();
    let mut painter = Painter::with_format(&canvas, PixelFormatEnum::ABGR8888);

    let caller_clip = SRect::new(2, 3, 20, 21);
    canvas.set_clip_rect(caller_clip);
    canvas.set_blend_mode(BlendMode::Add);

    let mesh = primitive(screen(), BLUE, screen());
    paint(
        &mut painter,
        &mut canvas,
        vec![mesh],
        Some(SRect::new(16, 16, 16, 16)),
    );

    assert_eq!(
        canvas.clip_rect(),
        ClippingRect::Some(caller_clip),
        "the caller's clip must come back"
    );
    assert_eq!(
        canvas.blend_mode(),
        BlendMode::Add,
        "the caller's blend mode must come back"
    );

    painter.destroy();
}

/// A5: a frame whose every primitive falls outside `damage` draws nothing and,
/// in particular, does not clear the caller's clip.
#[test]
fn empty_damaged_frame_leaves_the_caller_clip_alone() {
    let _guard = SDL_LOCK.lock().unwrap_or_else(|e| e.into_inner());
    let (_sdl, mut canvas) = canvas();
    let mut painter = Painter::with_format(&canvas, PixelFormatEnum::ABGR8888);

    let caller_clip = SRect::new(1, 1, 10, 10);
    canvas.set_clip_rect(caller_clip);

    // A quad entirely left of a damage rect on the right.
    let far = primitive(
        Rect::from_min_max(pos2(0.0, 0.0), pos2(8.0, 8.0)),
        Color32::from_rgb(240, 240, 0),
        screen(),
    );
    paint(
        &mut painter,
        &mut canvas,
        vec![far],
        Some(SRect::new(24, 24, 8, 8)),
    );

    assert_eq!(
        canvas.clip_rect(),
        ClippingRect::Some(caller_clip),
        "an empty damaged frame must not touch the caller's clip"
    );
    assert_eq!(pixel(&canvas, 4, 4), BACKDROP, "nothing may be drawn");
    canvas.set_clip_rect(None);

    painter.destroy();
}

/// A6: with no damage the paint is the plain whole-frame one — every primitive
/// lands where it is, and the caller's clip (none) comes back unchanged.
#[test]
fn a_full_frame_without_damage_paints_everything() {
    let _guard = SDL_LOCK.lock().unwrap_or_else(|e| e.into_inner());
    let (_sdl, mut canvas) = canvas();
    let mut painter = Painter::with_format(&canvas, PixelFormatEnum::ABGR8888);

    let left = primitive(
        Rect::from_min_max(pos2(0.0, 0.0), pos2(16.0, 16.0)),
        RED,
        screen(),
    );
    let right = primitive(
        Rect::from_min_max(pos2(16.0, 0.0), pos2(32.0, 16.0)),
        BLUE,
        screen(),
    );
    paint(&mut painter, &mut canvas, vec![left, right], None);

    assert_eq!(pixel(&canvas, 8, 8), [200, 40, 40, 255]);
    assert_eq!(pixel(&canvas, 24, 8), [20, 60, 220, 255]);
    assert_eq!(pixel(&canvas, 8, 24), BACKDROP);
    assert_eq!(canvas.clip_rect(), ClippingRect::None);

    painter.destroy();
}

/// A4: a texture is fully uploaded at one size, then fully uploaded at a larger
/// size, then patched. The patch lands at its offset in the *new* size, and the
/// pixels the earlier upload left in the top-left corner survive, so the texture
/// was replaced at the new size rather than kept at the old one with new pixels.
#[test]
fn a_resized_texture_is_replaced_before_a_patch_lands() {
    let _guard = SDL_LOCK.lock().unwrap_or_else(|e| e.into_inner());
    let (_sdl, mut canvas) = canvas();
    let mut painter = Painter::with_format(&canvas, PixelFormatEnum::ABGR8888);
    let id = TextureId::Managed(9);

    // Frame 1: 8x8 red.
    let mut frame = egui::TexturesDelta::default();
    frame.push(
        id,
        ImageDelta::full(solid(8, 8, RED), TextureOptions::NEAREST),
    );
    painter
        .paint_and_update_textures_within(&mut canvas, 1.0, &mut frame, Vec::new(), None)
        .unwrap();

    // Frame 2: 16x16 blue — a new size, so the 8x8 texture must be replaced.
    let mut frame = egui::TexturesDelta::default();
    frame.push(
        id,
        ImageDelta::full(solid(16, 16, BLUE), TextureOptions::NEAREST),
    );
    painter
        .paint_and_update_textures_within(&mut canvas, 1.0, &mut frame, Vec::new(), None)
        .unwrap();

    // Frame 3: a green patch at (12, 12), inside the 16x16 texture.
    let mut frame = egui::TexturesDelta::default();
    frame.push(
        id,
        ImageDelta::partial([12, 12], solid(4, 4, GREEN), TextureOptions::NEAREST),
    );
    painter
        .paint_and_update_textures_within(&mut canvas, 1.0, &mut frame, Vec::new(), None)
        .unwrap();

    // Frame 4: draw the whole texture over the screen (uv 0..1) and read it back.
    let prim = ClippedPrimitive {
        clip_rect: screen(),
        // The 16x16 texture is drawn into the top-left 16x16 of the screen so a
        // read-back of a texel is an exact 1:1 sample.
        primitive: Primitive::Mesh(textured_quad(
            Rect::from_min_max(pos2(0.0, 0.0), pos2(16.0, 16.0)),
            id,
        )),
    };
    paint(&mut painter, &mut canvas, vec![prim], None);

    assert_eq!(
        pixel(&canvas, 12, 12),
        [10, 220, 10, 255],
        "the patch must land at (12, 12) in the new 16x16 texture"
    );
    assert_eq!(
        pixel(&canvas, 2, 2),
        [20, 60, 220, 255],
        "the rest of the new-size texture must be the blue full upload"
    );

    painter.destroy();
}

/// A7: the same contract through the real `EguiCanvas` entry. A full `paint`
/// covers the screen; a `paint_within` afterwards updates only the damaged part
/// and leaves the rest of the canvas as it was.
#[test]
fn egui_canvas_paints_only_the_damaged_part() {
    use egui_sdl2::EguiCanvas;

    let _guard = SDL_LOCK.lock().unwrap_or_else(|e| e.into_inner());
    let (_sdl, mut canvas) = canvas();
    let mut egui = EguiCanvas::new(&canvas);
    // No fade-in: the first painted frames must show the square's final colours,
    // not a blend of them toward the background.
    egui.ctx.all_styles_mut(|style| style.animation_time = 0.0);

    // A red square over the whole screen with a blue square in its top-left.
    let backgrounds = |ctx: &egui::Context, blue_at: egui::Pos2| {
        egui::Area::new(egui::Id::unique("damage-bg"))
            .fixed_pos(egui::pos2(0.0, 0.0))
            .show(ctx, |ui| {
                let (rect, _) =
                    ui.allocate_exact_size(pos2(32.0, 32.0).to_vec2(), egui::Sense::hover());
                ui.painter().rect_filled(rect, 0.0, RED);
                let small = egui::Rect::from_min_size(blue_at, egui::vec2(8.0, 8.0));
                ui.painter().rect_filled(small, 0.0, BLUE);
            });
    };

    // Frame 1 is egui's sizing pass; frame 2 paints fully with the blue square
    // in the top-left.
    for _ in 0..3 {
        egui.run(|ctx| backgrounds(ctx, egui::pos2(0.0, 0.0)));
        canvas.set_draw_color(Color::RGB(BACKDROP[0], BACKDROP[1], BACKDROP[2]));
        canvas.clear();
        egui.paint(&mut canvas);
    }
    assert_eq!(pixel(&canvas, 2, 2), [20, 60, 220, 255], "blue square");

    // Frame 3: move the blue square to the bottom-right, clear the canvas back
    // to the backdrop (as a caller drawing a fresh frame would), then paint only
    // a damage rect around the square's *old* spot. The old blue must be
    // replaced by the red that is now there; the rest of the canvas keeps the
    // backdrop, since nothing outside the damage was repainted.
    for _ in 0..2 {
        egui.run(|ctx| backgrounds(ctx, egui::pos2(24.0, 24.0)));
        canvas.set_draw_color(Color::RGB(BACKDROP[0], BACKDROP[1], BACKDROP[2]));
        canvas.clear();
        let ppp = egui.run_output.pixels_per_point;
        let damage = SRect::new(0, 0, (8.0 * ppp) as u32, (8.0 * ppp) as u32);
        egui.paint_within(&mut canvas, Some(damage));
    }
    assert_eq!(
        pixel(&canvas, 2, 2),
        [200, 40, 40, 255],
        "the damaged area must be repainted red"
    );
    assert_eq!(
        pixel(&canvas, 20, 20),
        BACKDROP,
        "the area outside the damage, having been cleared, must not be repainted"
    );

    egui.destroy();
}
