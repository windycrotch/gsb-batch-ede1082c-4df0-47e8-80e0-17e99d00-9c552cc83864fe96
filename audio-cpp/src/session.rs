//! 任务会话（Session）：离线执行 + 流式处理。
//!
//! 会话由 [`crate::Model::create_task_session`] 创建，按其任务与运行模式
//! 分为：
//! - 离线（`RunMode::Offline`）：`run()` 一次执行、一次结果；
//! - 流式（`RunMode::Streaming`）：`start()` → `process_audio()` → `finish()`，
//!   期间通过事件回调或 `process_audio` 的返回值接收流事件。
//!
//! # 事件回调与轮次隔离
//!
//! 流式事件的归属由一个纯 Rust 路由核心（[`audio_stream::EventRouter`]）
//! 统一管理，C 侧只保留一个固定的 trampoline，回调的注册 / 热替换 / 轮次
//! 切换全部在 Rust 侧完成，从而保证：
//!
//! - **热替换安全**：[`Session::set_event_callback`] 返回后，旧回调保证不再
//!   被任何线程调用；替换瞬间正在执行的回调允许跑完，但后续事件只投递给
//!   新回调。
//! - **轮次隔离**：每次 `start` / `reset` 开启一个新“轮次”，新一轮事件进入
//!   全新队列，上一轮残留事件不可能混入新一轮的收集结果。
//! - **panic 安全**：回调内 panic 被捕获截停（panic 穿过 `extern "C"` 是
//!   未定义行为），会话仍可继续处理后续音频，事件不丢不重。
//!
//! 路由核心与 C/FFI 解耦，可在不依赖模型权重的情况下用假事件源完整测试。

use std::ffi::{CStr, c_char, c_void};
use std::os::raw::c_int;
use std::ptr;
use std::sync::Arc;

use audio_cpp_sys::*;
use audio_stream::{EventRouter, RouteError};

use crate::error::Error;
use crate::ffi;
use crate::model::Model;
use crate::registry::RegistryGuard;
use crate::request::IntoRequest;
use crate::types::{Backend, RunMode, StreamEvent, StreamingPolicy, TaskKind, TaskResult};

/// shim 事件回调的 C 桥接函数（trampoline）。
///
/// 整个会话生命周期内 C 侧只绑定这一个函数，`user_data` 指向
/// `Arc<EventRouter<StreamEvent>>` 的裸指针。事件 JSON 由 shim 一次性构造，
/// 解析为 Rust 类型后交给路由器分发；具体投递给哪个回调、属于哪一轮，
/// 完全由路由器决定。
///
/// 用户闭包中的 panic 在路由器内部被捕获，**不会**传播到这里：panic 穿过
/// `extern "C"` 是未定义行为，回调内 panic 一律在路由层截停。
unsafe extern "C" fn stream_event_cb(
    user_data: *mut c_void,
    event_json: *const c_char,
    _is_final: c_int,
) {
    if user_data.is_null() || event_json.is_null() {
        return;
    }
    // SAFETY: user_data 是 Session::from_raw 里 Arc::into_raw 产出的
    // Arc<EventRouter> 裸指针，其独立所有权保证 router 在 Drop 配对回收前
    // 始终有效；这里只借用、不增减引用计数。
    let router = unsafe { &*user_data.cast::<EventRouter<StreamEvent>>() };
    // SAFETY: shim 保证 event_json 是 NUL 结尾的 UTF-8 JSON。
    let json = unsafe { CStr::from_ptr(event_json) }
        .to_string_lossy()
        .into_owned();
    // 事件 JSON 契约不符：忽略该事件（不影响会话其余事件的归属）。
    let Ok(event) = serde_json::from_str::<StreamEvent>(&json) else {
        return;
    };
    router.dispatch(event);
}

/// 把路由层错误映射为高层 [`Error`]。
fn map_route_error(err: RouteError<StreamEvent>) -> Error {
    match err {
        RouteError::InvalidState(msg) => Error::InvalidState(msg),
        RouteError::Ffi(msg) => Error::Ffi(msg),
        RouteError::Block { message, events } => Error::StreamingBlock { message, events },
    }
}

/// 一次 process_audio 的路由层产出：同步 JSON 指针 + 该块收集到的事件。
pub(crate) struct ProcessOutcome {
    /// shim 同步返回的事件 JSON 指针（可能为空；所有权归调用方释放）。
    sync_event_json: *mut c_char,
    /// 该块经回调收集到的全部事件（恰好属于本块）。
    events: Vec<StreamEvent>,
}

/// 任务会话。
pub struct Session {
    raw: *mut audiocpp_session,
    /// 流式事件路由核心。
    router: Arc<EventRouter<StreamEvent>>,
    /// 注册给 C 侧 trampoline 的 user_data：`Arc::into_raw(router.clone())`
    /// 的独立所有权克隆，Drop 解绑 sink 后用配对的 `Arc::from_raw` 回收。
    sink_user_data: *mut c_void,
    /// 共享持有 C 注册表：`Model` / `Registry` 先释放不影响会话继续工作。
    _guard: RegistryGuard,
    /// 创建会话时请求的计算后端（见 [`Session::backend`]）。
    backend: Backend,
}

// 裸指针字段不影响既有 Send 结论：router 本身 Send，C 句柄只做所有权转移。
unsafe impl Send for Session {}

impl Session {
    /// 从原始 C 句柄包装（仅内部使用）。
    pub(crate) fn from_raw(
        raw: *mut audiocpp_session,
        guard: RegistryGuard,
        backend: Backend,
    ) -> Self {
        let router = EventRouter::<StreamEvent>::new();
        // 注册唯一的 trampoline。给 C 侧一个*独立所有权*的 Arc 克隆
        // （Arc::into_raw），其地址作为 user_data。这样即便 C 侧在解绑后仍
        // 有在途回调持有该指针，router 也不会提前释放；Drop 中先解绑 sink、
        // 再用配对的 Arc::from_raw 回收这份克隆，所有权闭合、无悬垂指针。
        // SAFETY: 本指针由 Arc::into_raw 产生，且仅在 Drop 的 from_raw 中回收一次。
        let sink_user_data = Arc::into_raw(router.clone()).cast::<c_void>() as *mut c_void;
        unsafe {
            audiocpp_session_set_event_sink(raw, Some(stream_event_cb), sink_user_data);
        }
        Self {
            raw,
            router,
            sink_user_data,
            _guard: guard,
            backend,
        }
    }

    /// 内部使用：获取路由核心引用（供 [`StreamingSession`] 复用）。
    pub(crate) fn router(&self) -> &Arc<EventRouter<StreamEvent>> {
        &self.router
    }

    /// 模型族名（借用的 C 字符串，即刻拷贝为 Rust 字符串）。
    pub fn family(&self) -> String {
        unsafe {
            let p = audiocpp_session_family(self.raw);
            if p.is_null() {
                String::new()
            } else {
                std::ffi::CStr::from_ptr(p).to_string_lossy().into_owned()
            }
        }
    }

    /// 任务种类（如 `"vad"`）。
    pub fn task_kind(&self) -> String {
        unsafe {
            let p = audiocpp_session_task_kind(self.raw);
            if p.is_null() {
                String::new()
            } else {
                std::ffi::CStr::from_ptr(p).to_string_lossy().into_owned()
            }
        }
    }

    /// 运行模式（如 `"offline"` / `"streaming"`）。
    pub fn run_mode(&self) -> String {
        unsafe {
            let p = audiocpp_session_run_mode(self.raw);
            if p.is_null() {
                String::new()
            } else {
                std::ffi::CStr::from_ptr(p).to_string_lossy().into_owned()
            }
        }
    }

    /// 创建会话时请求的计算后端。
    ///
    /// 这是传给 [`crate::Model::create_task_session`] 的 `backend` 参数原样
    /// 记录，不经过上游再查询——C ABI 与上游引擎目前均无“实际落定后端”
    /// 查询接口。显式传 `Backend::Cpu/Vulkan/...` 时返回值即实际后端；
    /// 传 `Backend::Best` 时引擎内部按可用设备解析，返回值只能说明
    /// “请求的是自动选择”，不要据此显示具体设备名。
    pub fn backend(&self) -> Backend {
        self.backend
    }

    /// 流式策略描述（输入/输出类型、推荐分块大小）。
    ///
    /// # Errors
    ///
    /// C ABI 调用失败或返回的 JSON 无法解析时返回对应 [`Error`] 变体。
    pub fn streaming_policy(&self) -> Result<StreamingPolicy, Error> {
        let mut out: *mut c_char = ptr::null_mut();
        ffi::check_rc(unsafe { audiocpp_session_streaming_policy_json(self.raw, &mut out) })?;
        let json = unsafe { ffi::take_string(out)? };
        serde_json::from_str(&json).map_err(Error::from)
    }

    /// 为一次请求做准备（离线与流式共用）。
    ///
    /// `request` 为 [`crate::request::IntoRequest`]，可用类型化的
    /// [`crate::request::Request`] 枚举（推荐，每个任务一种变体），或任意
    /// JSON 字符串。携带 `audio` / `text` / `voice` 等输入，或用 `audio_path`
    /// 指向本地 WAV 文件。空请求可传 `()`。
    ///
    /// # Errors
    ///
    /// 请求序列化失败、路径含 NUL，或 C ABI 调用失败时返回对应 [`Error`] 变体。
    pub fn prepare<R: IntoRequest>(&self, request: R) -> Result<(), Error> {
        let json = request.into_request()?.to_json()?;
        let req_c = ffi::cstring(&json)?;
        ffi::check_rc(unsafe {
            audiocpp_session_prepare(self.raw, req_c.as_ptr() as *const c_char)
        })
    }

    /// 注册流式事件回调；调用 `None` 清除。
    ///
    /// 回调会在每次流事件产生时被调用（可能来自 C++ 侧线程），其内容是
    /// 解析为 [`StreamEvent`] 的对象。回调内不得再调用本会话的方法
    /// （含 `set_event_callback`/`reset`，否则可能死锁）；回调内的 panic
    /// 会被捕获忽略，不会传播。
    ///
    /// 以 `&self` 提供（内部有路由锁保护），因此可在持有 `&Session`
    /// 的任意线程上注册 / 更换回调。**热替换保证**：本方法返回后，旧回调
    /// 不会再被任何线程调用；替换瞬间正在执行的回调允许跑完，但替换之后
    /// 的事件只投递给新回调。同一个会话只保留一份回调。
    pub fn set_event_callback<F>(&self, cb: Option<F>)
    where
        F: FnMut(StreamEvent) + Send + 'static,
    {
        self.router.set_user_callback(cb);
    }

    /// 开始一次流式任务（先 `prepare` 再进入流式读取循环）。
    ///
    /// 内部同时开启一个新的流式“轮次”：事件队列被整体换新，上一轮（若有）
    /// 的残留事件被封口，不会进入新一轮结果。
    ///
    /// `request` 同 [`Session::prepare`]，类型化枚举或 JSON 字符串均可；
    /// 空请求传 `()`。
    ///
    /// # Errors
    ///
    /// 请求序列化失败、路径含 NUL，或 C ABI 调用失败时返回对应 [`Error`] 变体。
    /// 底层 start 失败时不切换轮次，状态原样保留。
    pub fn start<R: IntoRequest>(&self, request: R) -> Result<(), Error> {
        let json = request.into_request()?.to_json()?;
        let req_c = ffi::cstring(&json)?;
        let raw = self.raw;
        self.router
            .start_round(|| {
                ffi::check_rc(unsafe {
                    audiocpp_session_start(raw, req_c.as_ptr() as *const c_char)
                })
                .map_err(|_| ffi::last_error())
            })
            .map_err(map_route_error)
    }

    /// 将一段音频送入流式会话，返回该块触发的第一个事件（若有）。
    ///
    /// `samples` 为 `float` 采样（-1..1），`start_sample` 为该块在输入流中的
    /// 起始采样点。若同时注册了事件回调，事件会经回调到达；返回值是
    /// shim 同步返回的事件 JSON。
    ///
    /// 生命周期：仅在 `start` 之后、`finish` 之前可用；否则返回
    /// [`Error::InvalidState`]（明确错误而非 panic）。底层处理失败时，
    /// 该块已产生的事件随 [`Error::StreamingBlock`] 返回，不静默丢弃、
    /// 也不计入下一块。
    ///
    /// # Errors
    ///
    /// 非流式运行阶段返回 [`Error::InvalidState`]；C ABI 调用失败返回
    /// [`Error::StreamingBlock`]（携带已产生事件）；返回 JSON 无法解析时
    /// 返回对应 [`Error`] 变体。
    pub fn process_audio(
        &self,
        samples: &[f32],
        sample_rate: i32,
        channels: i32,
        start_sample: i64,
    ) -> Result<Option<StreamEvent>, Error> {
        // 与 StreamingSession::push_audio 共用同一个块驱动，保证一条调用路径
        // 只取一次路由块锁，不存在嵌套 run_block 的重入死锁。
        let outcome = self.drive_process_audio(samples, sample_rate, channels, start_sample)?;
        let out = outcome.sync_event_json;

        // 同步返回的事件（shim 的 out 指针）。注意：该事件通常也已经由
        // 回调路径分发过；这里只解析 shim 的同步返回值，不重复投递。
        if out.is_null() {
            return Ok(None);
        }
        let json = unsafe { ffi::take_string(out)? };
        Ok(Some(serde_json::from_str(&json).map_err(Error::from)?))
    }

    /// 一次 process_audio 的路由层产出由模块级 [`ProcessOutcome`] 承载。
    ///
    /// 在路由块锁保护下执行一次底层 process_audio。
    ///
    /// 这是 `process_audio` 与 `StreamingSession::push_audio` 的共同实现：
    /// 块队列的清空 / 排空、阶段校验、底层错误抢救全部在此一次性完成，
    /// 任何上层入口都不会重复取块锁。
    pub(crate) fn drive_process_audio(
        &self,
        samples: &[f32],
        sample_rate: i32,
        channels: i32,
        start_sample: i64,
    ) -> Result<ProcessOutcome, Error> {
        let mut out: *mut c_char = ptr::null_mut();
        // 空输入显式传 null，避免对悬垂指针做算术（C++ 侧视 count==0 跳过读取）。
        let ptr = if samples.is_empty() {
            ptr::null()
        } else {
            samples.as_ptr()
        };
        let len = samples.len();
        let raw = self.raw;
        let outcome = self
            .router
            .run_block(|| {
                ffi::check_rc(unsafe {
                    audiocpp_session_process_audio(
                        raw,
                        ptr,
                        len,
                        sample_rate,
                        channels,
                        start_sample,
                        &mut out,
                    )
                })
                .map_err(|_| ffi::last_error())
            })
            .map_err(map_route_error)?;
        Ok(ProcessOutcome {
            sync_event_json: out,
            events: outcome.events,
        })
    }

    /// 结束流式会话，返回最终 TaskResult。
    ///
    /// 必须在 `start` 之后调用；重复 `finish` 或未 `start` 时返回
    /// [`Error::InvalidState`] 而非 panic。
    ///
    /// # Errors
    ///
    /// 阶段非法返回 [`Error::InvalidState`]；C ABI 调用失败或返回的 JSON
    /// 无法解析时返回对应 [`Error`] 变体。`check_rc` 通过却无 payload 属于
    /// shim 违约，同样报错而非伪造空结果。
    pub fn finish(&self) -> Result<TaskResult, Error> {
        let raw = self.raw;
        // finish_round 把闭包的 String 错误包成 RouteError；成功值是已解析的
        // TaskResult（JSON 解析在闭包内完成，失败以 String 上抛）。
        self.router
            .finish_round(|| {
                let mut out: *mut c_char = ptr::null_mut();
                ffi::check_rc(unsafe { audiocpp_session_finish(raw, &mut out) })
                    .map_err(|_| ffi::last_error())?;
                if out.is_null() {
                    return Err(ffi::last_error());
                }
                // SAFETY: out 非空，是 shim 返回且尚未释放的 char*。
                let json = unsafe { ffi::take_string(out) }.map_err(|e| e.to_string())?;
                serde_json::from_str(&json).map_err(|e| e.to_string())
            })
            .map_err(map_route_error)
    }

    /// 离线执行一次请求，返回 TaskResult。
    ///
    /// 相当于 `prepare` + 一次完整执行（shim 内部已做 prepare）。`request`
    /// 同 [`Session::prepare`]，类型化枚举或 JSON 字符串均可。
    ///
    /// # Errors
    ///
    /// 请求序列化失败、路径含 NUL，或 C ABI 调用失败时返回对应 [`Error`] 变体。
    pub fn run_offline<R: IntoRequest>(&self, request: R) -> Result<TaskResult, Error> {
        let json = request.into_request()?.to_json()?;
        let req_c = ffi::cstring(&json)?;
        let mut out: *mut c_char = ptr::null_mut();
        ffi::check_rc(unsafe {
            audiocpp_session_run_offline(self.raw, req_c.as_ptr() as *const c_char, &mut out)
        })?;
        if out.is_null() {
            return Err(Error::Ffi(ffi::last_error()));
        }
        let json = unsafe { ffi::take_string(out)? };
        serde_json::from_str(&json).map_err(Error::from)
    }

    /// 重置流式会话内部状态（可复用会话对象重新开始）。
    ///
    /// 内部同时封口当前流式轮次并换新队列：reset 成功后，上一轮尚未排空
    /// 的事件与本路由器脱钩，再次 `start` 的新一轮事件不会出现在上一轮的
    /// 收集结果里。底层 reset 失败时不封口，状态原样保留。
    ///
    /// # Errors
    ///
    /// C ABI 调用失败时返回对应 [`Error`] 变体。
    pub fn reset(&self) -> Result<(), Error> {
        let raw = self.raw;
        self.router
            .reset_round(|| {
                ffi::check_rc(unsafe { audiocpp_session_reset(raw) }).map_err(|_| ffi::last_error())
            })
            .map_err(map_route_error)
    }
}

impl Drop for Session {
    fn drop(&mut self) {
        // 1) 先解绑 C 侧 sink：此后正常路径下 C 侧不再调用 trampoline。
        unsafe {
            audiocpp_session_set_event_sink(self.raw, None, ptr::null_mut());
            audiocpp_session_free(self.raw);
        }
        // 2) 回收注册给 C 侧的 Arc 独立所有权克隆。即便存在极端情况下仍在
        //    途的回调持有该裸指针，Arc 引用计数也会兜到其结束才释放 router，
        //    不会出现悬垂 user_data。
        // SAFETY: sink_user_data 由 from_raw 中的 Arc::into_raw 产生且只在此回收一次。
        unsafe {
            drop(Arc::from_raw(
                self.sink_user_data.cast::<EventRouter<StreamEvent>>(),
            ));
        }
    }
}

/// 流式会话的便捷封装。
///
/// 包装一个 [`Session`]，在路由核心上安装内部**收集器回调**，把 shim 的
/// 逐事件回调按轮次缓冲为队列，使调用方无需手动管理回调 + 锁。典型用法
/// （流式 ASR）：
///
/// ```
/// use audio_cpp::{Backend, Model, Registry, Request, RunMode, TaskKind};
/// use audio_cpp::session::StreamingSession;
/// # fn f() -> Result<(), audio_cpp::Error> {
/// # let registry = Registry::new()?;
/// # let model = registry.load("./qwen3-asr-0.6b-q8_0.gguf", None, None)?;
/// let session = model.create_task_session(
///     TaskKind::Asr, RunMode::Streaming, Backend::Cpu, 0, 1, None,
/// )?;
/// let mut stream = StreamingSession::from_session(session);
///
/// stream.start(Request::stream_asr().option("language", "auto"))?;
/// // 每块音频送入后，取出该块触发的全部事件（partial_text / is_final）
/// let samples: Vec<f32> = vec![0.0; 512];
/// let events = stream.push_audio(&samples, 16000, 1, 0)?;
/// for ev in &events {
///     if let Some(t) = &ev.partial_text {
///         println!("增量: {}", t.text);
///     }
/// }
/// let result = stream.finish()?;
/// # Ok(()) }
/// ```
///
/// 与底层 [`Session::process_audio`] 不同，`push_audio` 返回该块触发的
/// **所有**事件（经内部收集器按轮次收集），而不是单个事件。事件归属由
/// 路由核心保证：每块事件精确归属本块、每轮事件精确归属本轮，换回调 /
/// reset 不串味。不消费音频块的模型族（如流式 TTS）可跳过 `push_audio`，
/// 直接 `start` → `finish`。
pub struct StreamingSession {
    session: Session,
}

unsafe impl Send for StreamingSession {}

impl StreamingSession {
    /// 从现有会话包装（流式任务）。
    ///
    /// 安装一个收集器回调：路由器分发事件时把它压入“当前轮队列”。轮次切换
    /// 由路由器在 `start`/`reset` 内部完成，收集器本身无需更换，因此不依赖
    /// 调用方在每轮重新注册回调。
    pub fn from_session(session: Session) -> Self {
        // 收集器：把事件压入路由器分发时快照的当前轮队列。Arc 队列身份在
        // 轮次切换时整体换新，旧轮事件天然无法进入新轮队列。
        session.router().set_collector_callback(Some(
            |ev: StreamEvent, queue: &Arc<std::sync::Mutex<Vec<StreamEvent>>>| {
                if let Ok(mut v) = queue.lock() {
                    v.push(ev);
                }
            },
        ));
        Self { session }
    }

    /// 从模型创建流式会话并包装（等价于
    /// `create_task_session(Streaming)` + [`Self::from_session`]）。
    ///
    /// # Errors
    ///
    /// 底层无法创建流式会话时返回对应 [`Error`] 变体。
    pub fn from_model(
        model: &Model,
        task: TaskKind,
        backend: Backend,
        device: i32,
        threads: i32,
        session_options: Option<&str>,
    ) -> Result<Self, Error> {
        let session = model.create_task_session(
            task,
            RunMode::Streaming,
            backend,
            device,
            threads,
            session_options,
        )?;
        Ok(Self::from_session(session))
    }

    /// 开始流式任务（等价于 [`Session::start`]），同时开启新轮次、换新队列。
    ///
    /// # Errors
    ///
    /// 请求序列化失败、路径含 NUL，或 C ABI 调用失败时返回对应 [`Error`] 变体。
    pub fn start<R: IntoRequest>(&self, request: R) -> Result<(), Error> {
        self.session.start(request)
    }

    /// 送入一段音频，返回该块触发的全部流事件。
    ///
    /// 事件经路由核心的块串行逻辑收集：清空当前轮队列 → 调用底层
    /// [`Session::process_audio`] → 排空队列。因此返回的 `Vec` 恰好包含
    /// 本块触发的事件，不会混入其他块或其他轮次。
    ///
    /// # Errors
    ///
    /// 非 `start..finish` 阶段返回 [`Error::InvalidState`]（如 `finish` 之后
    /// 再推送，得到明确错误而非 panic）；底层处理失败时返回
    /// [`Error::StreamingBlock`]，其 `events` 携带该块报错前已产生的事件，
    /// 不静默丢弃、也不计入下一块。
    pub fn push_audio(
        &self,
        samples: &[f32],
        sample_rate: i32,
        channels: i32,
        start_sample: i64,
    ) -> Result<Vec<StreamEvent>, Error> {
        // 复用 Session 的块驱动：一次调用只取一次路由块锁，块队列的清空/
        // 排空与错误抢救由路由核心统一保证，避免与 process_audio 各自加锁。
        let outcome =
            self.session
                .drive_process_audio(samples, sample_rate, channels, start_sample)?;
        // shim 同步返回值（若有）在 StreamingSession 场景忽略并释放：事件已由
        // 收集器回调进入队列并体现在 events，避免同一事件重复暴露。
        if !outcome.sync_event_json.is_null() {
            unsafe { ffi::take_string(outcome.sync_event_json)? };
        }
        Ok(outcome.events)
    }

    /// 结束流式会话，返回最终结果（等价于 [`Session::finish`]）。
    ///
    /// # Errors
    ///
    /// 阶段非法或 C ABI 调用失败时返回对应 [`Error`] 变体。
    pub fn finish(&self) -> Result<TaskResult, Error> {
        self.session.finish()
    }

    /// 重置会话（等价于 [`Session::reset`]），并封口当前轮、换新事件队列。
    ///
    /// reset 成功后上一轮残留事件与本会话脱钩；再次 `start` 的新一轮事件
    /// 不会出现在上一轮收集结果里，无需调用方手动清空。
    ///
    /// # Errors
    ///
    /// C ABI 调用失败时返回对应 [`Error`] 变体。
    pub fn reset(&self) -> Result<(), Error> {
        self.session.reset()
    }

    /// 底层会话引用。
    ///
    /// 注意：经此引用调用 [`Session::set_event_callback`] 会替换
    /// [`StreamingSession`] 的内部收集器（路由核心只保留一份回调），导致
    /// `push_audio` 收不到事件。如需自定义回调，请直接使用 [`Session`]
    /// 而非本包装。
    pub fn session(&self) -> &Session {
        &self.session
    }

    /// 创建时请求的计算后端（等价于 [`Session::backend`]）。
    pub fn backend(&self) -> Backend {
        self.session.backend()
    }

    /// 底层会话可变引用。
    pub fn session_mut(&mut self) -> &mut Session {
        &mut self.session
    }
}
