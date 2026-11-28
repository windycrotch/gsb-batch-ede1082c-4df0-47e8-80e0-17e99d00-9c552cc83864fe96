// 纯 Rust 的假 C ABI 实现（`mock-ffi` feature 专用）。
//
// 本文件提供与 `capi.h` 同名、同 ABI 的 `audiocpp_*` 符号，但**不做任何真实
// 推理**，也不链接 C++ 引擎。用途是在无网络 / 无 `audio.cpp` 子模块 / 无模型
// 权重的环境下，让上层 `audio-cpp` 的流式事件路由逻辑能用本地假事件源驱动
// 并测试。
//
// 设计要点：
// - 句柄（registry / model / session）都是堆上的 Rust 结构，借用 `*mut`
//   伪装成不透明 C 句柄；各自的 `*_free` 负责回收。
// - 返回给上层的 `char*` 经 `CString::into_raw` 分配，由
//   `audiocpp_free_string` 回收，与真实 shim 的所有权约定一致。
// - 假会话在 `audiocpp_session_process_audio` 时把排队的假事件 JSON 通过
//   已注册的事件回调逐个分发，并可通过线程局部开关模拟底层失败。
//
// 仅在 `#[cfg(feature = "mock-ffi")]` 下编译；正式构建路径不含本文件。
// 本文件经 include! 引入，相关 allow 在 src/lib.rs 模块级统一声明。

use std::cell::RefCell;
use std::ffi::{CStr, CString, c_char, c_void};
use std::os::raw::c_int;
use std::ptr;
use std::sync::Mutex;

/// 不透明句柄类型（与 bindgen 产物布局兼容：零长数组的透明 repr(C) 结构）。
#[repr(C)]
#[derive(Debug, Copy, Clone)]
pub struct audiocpp_registry {
    _unused: [u8; 0],
}
#[repr(C)]
#[derive(Debug, Copy, Clone)]
pub struct audiocpp_model {
    _unused: [u8; 0],
}
#[repr(C)]
#[derive(Debug, Copy, Clone)]
pub struct audiocpp_session {
    _unused: [u8; 0],
}

/// 事件回调函数指针类型（与 capi.h 一致）。
pub type audiocpp_stream_event_cb = Option<
    unsafe extern "C" fn(
        user_data: *mut c_void,
        event_json: *const c_char,
        is_final: c_int,
    ),
>;

/// 全局“最近错误”文本。
static LAST_ERROR: Mutex<String> = Mutex::new(String::new());

fn set_error(msg: &str) {
    *LAST_ERROR.lock().unwrap() = msg.to_owned();
}

/// 线程局部假会话控制：在测试线程内配置下一次 `process_audio` 的行为。
///
/// - `queued_events`：下一次 process 要分发的假事件 JSON（按顺序）。
/// - `fail_next`：下一次 process / 边界调用是否返回非 0（模拟底层错误）。
#[derive(Default)]
struct MockControl {
    queued_events: Vec<String>,
    fail_next_process: bool,
    fail_next_boundary: bool,
}

thread_local! {
    static CONTROL: RefCell<MockControl> = RefCell::new(MockControl::default());
}

/// 测试辅助：让**当前线程**接下来创建的会话在下次 `process_audio` 时
/// 依次分发这些事件 JSON，并可选地令该次调用失败。
pub fn mock_plan_next_process(events: Vec<String>, fail: bool) {
    CONTROL.with(|c| {
        let mut c = c.borrow_mut();
        c.queued_events = events;
        c.fail_next_process = fail;
    });
}

/// 测试辅助：让当前线程下一次 start/reset/finish 返回失败。
pub fn mock_fail_next_boundary() {
    CONTROL.with(|c| c.borrow_mut().fail_next_boundary = true);
}

/// 假会话内部状态。
struct MockSession {
    family: String,
    task: String,
    mode: String,
    cb: audiocpp_stream_event_cb,
    user_data: *mut c_void,
}

// 裸指针仅供 C ABI 形态使用；mock 会话在测试内单线程驱动，Send 仅为满足
// 上层句柄跨线程转移的需要。
unsafe impl Send for MockSession {}

/// 把 Rust 字符串复制为 C 侧拥有的 `char*`（调用方须经 free_string 释放）。
fn into_c_string(s: &str) -> *mut c_char {
    CString::new(s)
        .expect("mock JSON 含 NUL")
        .into_raw()
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_last_error() -> *const c_char {
    // 泄漏一个静态缓冲指针即可：错误文本随全局锁更新，这里返回最近一次的
    // CString。为简单且安全，返回一个线程局部静态 CString 的指针。
    thread_local! {
        static ERR_BUF: RefCell<Option<CString>> = const { RefCell::new(None) };
    }
    let msg = LAST_ERROR.lock().unwrap().clone();
    ERR_BUF.with(|b| {
        *b.borrow_mut() = Some(CString::new(msg).unwrap_or_else(|_| CString::new("error").unwrap()));
        b.borrow().as_ref().unwrap().as_ptr()
    })
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_free_string(s: *mut c_char) {
    if !s.is_null() {
        // SAFETY: 该指针由 into_c_string 的 CString::into_raw 产生且只释放一次。
        unsafe {
            drop(CString::from_raw(s));
        }
    }
}

// ---------------- 注册表 ----------------

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_registry_default() -> *mut audiocpp_registry {
    Box::into_raw(Box::new(0u8)).cast()
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_registry_free(reg: *mut audiocpp_registry) {
    if !reg.is_null() {
        unsafe {
            drop(Box::from_raw(reg.cast::<u8>()));
        }
    }
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_registry_families_json(
    _reg: *const audiocpp_registry,
    out_json: *mut *mut c_char,
) -> c_int {
    unsafe { *out_json = into_c_string(r#"["silero_vad"]"#) };
    0
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_registry_loaders_json(
    _reg: *const audiocpp_registry,
    out_json: *mut *mut c_char,
) -> c_int {
    unsafe {
        *out_json = into_c_string(
            r#"{"loaders":[{"family":"silero_vad","capabilities":{"supported_tasks":[{"task":"vad","modes":["offline","streaming"]}],"languages":[],"supports_speaker_reference":false,"supports_style_condition":false,"supports_timestamps":false},"instructions_policy":"","api_endpoints":[]}]}"#,
        )
    };
    0
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_registry_devices_json(out_json: *mut *mut c_char) -> c_int {
    unsafe {
        *out_json = into_c_string(r#"[{"backend":"CPU","index":0,"name":"mock-cpu","type":"CPU"}]"#)
    };
    0
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_registry_supports_family(
    _reg: *const audiocpp_registry,
    family: *const c_char,
) -> c_int {
    if family.is_null() {
        return -1;
    }
    let s = unsafe { CStr::from_ptr(family) }.to_string_lossy();
    i32::from(s == "silero_vad")
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_registry_inspect_json(
    _reg: *const audiocpp_registry,
    _model_path: *const c_char,
    out_json: *mut *mut c_char,
) -> c_int {
    let json = r#"{"metadata":{"family":"silero_vad","variant":"mock","description":"mock","config_candidates":[],"weight_candidates":[]},"capabilities":{"supported_tasks":[],"languages":[],"supports_speaker_reference":false,"supports_style_condition":false,"supports_timestamps":false},"cli":{"request_options":[],"session_options":[],"load_options":[]},"discovered_configs":[],"discovered_weights":[],"model_root":""}"#;
    unsafe { *out_json = into_c_string(json) };
    0
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_registry_load(
    _reg: *const audiocpp_registry,
    _model_path: *const c_char,
    _family_hint: *const c_char,
    _load_options_json: *const c_char,
) -> *mut audiocpp_model {
    Box::into_raw(Box::new(0u8)).cast()
}

// ---------------- 模型 ----------------

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_model_free(model: *mut audiocpp_model) {
    if !model.is_null() {
        unsafe {
            drop(Box::from_raw(model.cast::<u8>()));
        }
    }
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_model_metadata_json(
    _model: *const audiocpp_model,
    out_json: *mut *mut c_char,
) -> c_int {
    let json = r#"{"family":"silero_vad","variant":"mock","description":"mock","config_candidates":[],"weight_candidates":[]}"#;
    unsafe { *out_json = into_c_string(json) };
    0
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_model_capabilities_json(
    _model: *const audiocpp_model,
    out_json: *mut *mut c_char,
) -> c_int {
    let json = r#"{"supported_tasks":[{"task":"vad","modes":["offline","streaming"]}],"languages":[],"supports_speaker_reference":false,"supports_style_condition":false,"supports_timestamps":false}"#;
    unsafe { *out_json = into_c_string(json) };
    0
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_model_create_task_session(
    _model: *const audiocpp_model,
    task: *const c_char,
    mode: *const c_char,
    _backend: *const c_char,
    _device: c_int,
    _threads: c_int,
    _session_options_json: *const c_char,
) -> *mut audiocpp_session {
    let task_s = if task.is_null() {
        String::new()
    } else {
        unsafe { CStr::from_ptr(task) }.to_string_lossy().into_owned()
    };
    let mode_s = if mode.is_null() {
        String::new()
    } else {
        unsafe { CStr::from_ptr(mode) }.to_string_lossy().into_owned()
    };
    let session = MockSession {
        family: "silero_vad".to_owned(),
        task: task_s,
        mode: mode_s,
        cb: None,
        user_data: ptr::null_mut(),
    };
    Box::into_raw(Box::new(session)).cast()
}

// ---------------- 会话 ----------------

/// 取回假会话的可变引用。
///
/// SAFETY: `session` 必须是 `audiocpp_model_create_task_session` 返回且尚未
/// free 的句柄。
unsafe fn mock_session<'a>(session: *mut audiocpp_session) -> Option<&'a mut MockSession> {
    if session.is_null() {
        None
    } else {
        Some(unsafe { &mut *session.cast::<MockSession>() })
    }
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_session_free(session: *mut audiocpp_session) {
    if !session.is_null() {
        unsafe {
            drop(Box::from_raw(session.cast::<MockSession>()));
        }
    }
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_session_family(session: *mut audiocpp_session) -> *const c_char {
    thread_local! {
        static BUF: RefCell<Option<CString>> = const { RefCell::new(None) };
    }
    let family = unsafe { mock_session(session) }
        .map_or_else(String::new, |s| s.family.clone());
    BUF.with(|b| {
        *b.borrow_mut() = Some(CString::new(family).unwrap());
        b.borrow().as_ref().unwrap().as_ptr()
    })
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_session_task_kind(session: *mut audiocpp_session) -> *const c_char {
    thread_local! {
        static BUF: RefCell<Option<CString>> = const { RefCell::new(None) };
    }
    let task = unsafe { mock_session(session) }.map_or_else(String::new, |s| s.task.clone());
    BUF.with(|b| {
        *b.borrow_mut() = Some(CString::new(task).unwrap());
        b.borrow().as_ref().unwrap().as_ptr()
    })
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_session_run_mode(session: *mut audiocpp_session) -> *const c_char {
    thread_local! {
        static BUF: RefCell<Option<CString>> = const { RefCell::new(None) };
    }
    let mode = unsafe { mock_session(session) }.map_or_else(String::new, |s| s.mode.clone());
    BUF.with(|b| {
        *b.borrow_mut() = Some(CString::new(mode).unwrap());
        b.borrow().as_ref().unwrap().as_ptr()
    })
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_session_streaming_policy_json(
    _session: *mut audiocpp_session,
    out_json: *mut *mut c_char,
) -> c_int {
    let json = r#"{"input":"audio_chunks","output":"pull_events","preferred_audio_chunk_samples":512,"preferred_audio_chunk_seconds":0.032}"#;
    unsafe { *out_json = into_c_string(json) };
    0
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_session_prepare(
    _session: *mut audiocpp_session,
    _request_json: *const c_char,
) -> c_int {
    0
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_session_run_offline(
    _session: *mut audiocpp_session,
    _request_json: *const c_char,
    out_json: *mut *mut c_char,
) -> c_int {
    let json = r#"{"speech_segments":[],"speaker_turns":[],"text_output":null,"audio_output":null,"named_audio_outputs":[],"word_timestamps":[],"custom_schema_output":null,"artifact_output":null,"output_artifacts":[]}"#;
    unsafe { *out_json = into_c_string(json) };
    0
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_session_set_event_sink(
    session: *mut audiocpp_session,
    cb: audiocpp_stream_event_cb,
    user_data: *mut c_void,
) {
    if let Some(s) = unsafe { mock_session(session) } {
        s.cb = cb;
        s.user_data = user_data;
    }
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_session_start(
    _session: *mut audiocpp_session,
    _request_json: *const c_char,
) -> c_int {
    let fail = CONTROL.with(|c| {
        let f = c.borrow().fail_next_boundary;
        if f {
            c.borrow_mut().fail_next_boundary = false;
        }
        f
    });
    if fail {
        set_error("mock: start 失败");
        return 1;
    }
    0
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_session_reset(session: *mut audiocpp_session) -> c_int {
    let fail = CONTROL.with(|c| {
        let f = c.borrow().fail_next_boundary;
        if f {
            c.borrow_mut().fail_next_boundary = false;
        }
        f
    });
    if fail {
        set_error("mock: reset 失败");
        return 1;
    }
    // reset 清掉尚未消费的排队事件，模拟引擎内部状态重置。
    CONTROL.with(|c| c.borrow_mut().queued_events.clear());
    let _ = session;
    0
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_session_finish(
    _session: *mut audiocpp_session,
    out_json: *mut *mut c_char,
) -> c_int {
    let fail = CONTROL.with(|c| {
        let f = c.borrow().fail_next_boundary;
        if f {
            c.borrow_mut().fail_next_boundary = false;
        }
        f
    });
    if fail {
        set_error("mock: finish 失败");
        return 1;
    }
    let json = r#"{"speech_segments":[],"speaker_turns":[],"text_output":null,"audio_output":null,"named_audio_outputs":[],"word_timestamps":[],"custom_schema_output":null,"artifact_output":null,"output_artifacts":[]}"#;
    unsafe { *out_json = into_c_string(json) };
    0
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_session_process_audio(
    session: *mut audiocpp_session,
    _samples: *const f32,
    _count: usize,
    _sample_rate: c_int,
    _channels: c_int,
    _start_sample: i64,
    out_event_json: *mut *mut c_char,
) -> c_int {
    // 取出本次计划的事件与失败标志（一次性消费）。
    let (events, fail) = CONTROL.with(|c| {
        let mut c = c.borrow_mut();
        (
            std::mem::take(&mut c.queued_events),
            if c.fail_next_process {
                c.fail_next_process = false;
                true
            } else {
                false
            },
        )
    });

    // 通过已注册的回调逐个分发假事件（模拟 shim 的事件回调路径）。
    if let Some(s) = unsafe { mock_session(session) }
        && let Some(cb) = s.cb
    {
        for (i, json) in events.iter().enumerate() {
            let c = CString::new(json.as_str()).expect("mock 事件 JSON 含 NUL");
            let is_final = c_int::from(i + 1 == events.len());
            // SAFETY: 回调由上层注册，user_data 指向其 EventRouter，
            // 生命周期覆盖会话全程。
            unsafe { cb(s.user_data, c.as_ptr(), is_final) };
        }
    }

    // 同步返回值：mock 不在 out 指针产出同步事件（事件均走回调），置空。
    if !out_event_json.is_null() {
        unsafe { *out_event_json = ptr::null_mut() };
    }

    if fail {
        set_error("mock: process_audio 底层错误");
        return 1;
    }
    0
}

// ---------------- wav 音频（mock） ----------------

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_audio_load_wav(
    _path: *const c_char,
    sample_rate: *mut c_int,
    channels: *mut c_int,
    count: *mut usize,
    samples: *mut *mut f32,
) -> c_int {
    // 返回 1024 个静音采样，足够上层测试走通加载/释放路径。
    let n = 1024usize;
    let buf: Vec<f32> = vec![0.0; n];
    let mut buf = std::mem::ManuallyDrop::new(buf);
    let ptr = buf.as_mut_ptr();
    unsafe {
        if !sample_rate.is_null() {
            *sample_rate = 16000;
        }
        if !channels.is_null() {
            *channels = 1;
        }
        if !count.is_null() {
            *count = n;
        }
        if !samples.is_null() {
            *samples = ptr;
        }
    }
    0
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn audiocpp_audio_free(samples: *mut f32) {
    if !samples.is_null() {
        // 与 load_wav 的 Vec 分配配对：重建 Vec 后释放。
        unsafe {
            drop(Vec::from_raw_parts(samples, 1024, 1024));
        }
    }
}
