#![cfg(feature = "mock-ffi")]
#![allow(clippy::unwrap_used, clippy::expect_used)]
use audio_cpp::session::StreamingSession;
use audio_cpp::{Backend, Registry, RunMode, TaskKind};

#[test]
fn many_session_create_and_drop_no_leak_or_double_free() {
    for _ in 0..200 {
        let registry = Registry::new().unwrap();
        let model = registry.load("m.gguf", None, None).unwrap();
        let session = model
            .create_task_session(TaskKind::Vad, RunMode::Streaming, Backend::Cpu, 0, 1, None)
            .unwrap();
        let stream = StreamingSession::from_session(session);
        stream.start(()).unwrap();
        // 装一个回调再换掉，覆盖回调箱的分配/释放路径。
        stream
            .session()
            .set_event_callback(Some(|_ev: audio_cpp::StreamEvent| {}));
        let none_cb: Option<fn(audio_cpp::StreamEvent)> = None;
        stream.session().set_event_callback(none_cb);
        stream.reset().unwrap();
        stream.start(()).unwrap();
        stream.finish().unwrap();
        // drop 在这里发生
    }
}
