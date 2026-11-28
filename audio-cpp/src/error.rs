//! 统一错误类型。

use std::path::PathBuf;

use crate::types::StreamEvent;

/// audio-cpp 高层 API 的错误类型。
#[derive(Debug, thiserror::Error)]
pub enum Error {
    /// C ABI 调用失败（返回非 0），`msg` 为 shim 的 `audiocpp_last_error()`。
    #[error("C ABI 调用失败: {0}")]
    Ffi(String),

    /// C++ 侧返回空句柄（如加载模型 / 创建会话失败），`msg` 为错误信息。
    #[error("空句柄: {0}")]
    NullHandle(String),

    /// JSON 解析 / 序列化错误。
    #[error("JSON 错误: {0}")]
    Json(#[from] serde_json::Error),

    /// 字符串或路径中含 NUL 字节，无法转为 C 字符串。
    #[error("参数含 NUL 字节: {0}")]
    Nul(#[from] std::ffi::NulError),

    /// 路径含非法 UTF-8（capi.h 约定所有字符串均为 UTF-8）。
    #[error("路径不是合法 UTF-8: {0}")]
    NonUtf8Path(PathBuf),

    /// 在非法的流式生命周期阶段调用方法（如 `finish` 之后再 `push_audio`、
    /// 未 `start` 就推送块）。携带可读原因，返回错误而非 panic。
    #[error("流式会话状态非法: {0}")]
    InvalidState(String),

    /// 一块音频的底层处理失败（`push_audio` / `process_audio` 返回 `Err`）。
    ///
    /// 该块在报错前**已经产生的事件**随错误一起返回（`events`）：调用方
    /// 既能通过本错误、也能通过此前的回调观察到这些事件；它们不会被静默
    /// 丢弃，也不会被算作下一块的事件。`message` 是底层错误的如实描述。
    #[error("流式音频块处理失败: {message}（该块已产生 {} 个事件，随错误返回）", events.len())]
    StreamingBlock {
        /// 底层错误的如实描述。
        message: String,
        /// 该块已产生、随错误抢救回来的事件。
        events: Vec<StreamEvent>,
    },

    /// 其他运行时错误（如示例中用户自选解码库的失败信息）。
    #[error("{0}")]
    Other(String),
}
