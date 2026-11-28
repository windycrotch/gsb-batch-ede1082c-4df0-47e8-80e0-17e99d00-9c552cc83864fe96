//! 基于本地假事件源（`mock-ffi`）的流式事件路由集成测试。
//!
//! 这些测试**不依赖真实模型权重、不联网、不编译 C++ 引擎**：底层
//! `audiocpp_*` 全部由 audio-cpp-sys 的纯 Rust 假实现提供。假会话在每次
//! `process_audio` 时把测试预先排好的事件 JSON 经事件回调分发，并可模拟
//! 底层失败，从而端到端验证：
//!
//! - 每块事件精确归属本块、每轮事件精确归属本轮；
//! - 回调热替换后旧回调不再被调用；
//! - reset 后重新 start 的事件不混入上一轮；
//! - 底层 process 失败时已产生事件随错误返回、不丢不串；
//! - finish 之后再 push_audio 返回明确错误而非 panic；
//! - 回调 panic 不影响会话继续；
//! - 并发 push / 换回调 / reset 下每个事件恰好被一个有效回调接收一次。
#![cfg(feature = "mock-ffi")]
#![allow(clippy::unwrap_used, clippy::expect_used)]

use std::sync::Arc;
use std::sync::Mutex;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::thread;
use std::time::Duration;

use audio_cpp::audio_cpp_sys::{mock_fail_next_boundary, mock_plan_next_process};
use audio_cpp::session::StreamingSession;
use audio_cpp::{Backend, Error, Registry, RunMode, StreamEvent, TaskKind};

/// 构造一个带 `partial_text` 的最小合法 StreamEvent JSON。
fn event_json(id: u32, text: &str) -> String {
    format!(
        r#"{{
            "voice_activity": [],
            "partial_text": {{ "text": "{text}-{id}", "language": "zh" }},
            "audio_output": null,
            "named_audio_outputs": [],
            "speaker_turns": [],
            "word_timestamps": [],
            "output_artifacts": [],
            "is_final": false
        }}"#
    )
}

/// 从事件里取出 partial_text 文本，便于断言。
fn text_of(ev: &StreamEvent) -> String {
    ev.partial_text
        .as_ref()
        .map(|t| t.text.clone())
        .unwrap_or_default()
}

/// 用假注册表/模型创建一个流式会话包装。
fn mock_stream() -> StreamingSession {
    let registry = Registry::new().unwrap();
    let model = registry
        .load("mock-model.gguf", None, None)
        .unwrap_or_else(|_| panic!("mock load 不应失败"));
    let session = model
        .create_task_session(TaskKind::Asr, RunMode::Streaming, Backend::Cpu, 0, 1, None)
        .unwrap();
    StreamingSession::from_session(session)
}

/// 让下一次 process_audio 分发给定 id 的事件（成功路径）。
fn plan_events(ids: &[u32]) {
    let jsons = ids.iter().map(|&i| event_json(i, "ev")).collect::<Vec<_>>();
    mock_plan_next_process(jsons, false);
}

#[test]
fn block_events_belong_to_that_block_only() {
    let stream = mock_stream();
    stream.start(()).unwrap();

    plan_events(&[1, 2]);
    let block1 = stream.push_audio(&[0.0; 8], 16000, 1, 0).unwrap();
    assert_eq!(block1.len(), 2);
    assert_eq!(text_of(&block1[0]), "ev-1");
    assert_eq!(text_of(&block1[1]), "ev-2");

    plan_events(&[3]);
    let block2 = stream.push_audio(&[0.0; 8], 16000, 1, 8).unwrap();
    // 上一块事件不残留进下一块。
    assert_eq!(block2.len(), 1);
    assert_eq!(text_of(&block2[0]), "ev-3");

    stream.finish().unwrap();
}

#[test]
fn reset_then_start_does_not_leak_previous_round() {
    let stream = mock_stream();
    stream.start(()).unwrap();

    plan_events(&[100]);
    let first = stream.push_audio(&[0.0; 8], 16000, 1, 0).unwrap();
    assert_eq!(text_of(&first[0]), "ev-100");

    stream.reset().unwrap();
    stream.start(()).unwrap();

    plan_events(&[200]);
    let second = stream.push_audio(&[0.0; 8], 16000, 1, 0).unwrap();
    // 新一轮只含新事件，上一轮 100 绝不混入。
    assert_eq!(second.len(), 1);
    assert_eq!(text_of(&second[0]), "ev-200");

    stream.finish().unwrap();
}

#[test]
fn swapped_callback_stops_receiving_after_return() {
    let stream = mock_stream();
    stream.start(()).unwrap();

    let old_hits = Arc::new(AtomicUsize::new(0));
    let new_hits = Arc::new(AtomicUsize::new(0));
    let old = old_hits.clone();
    stream
        .session()
        .set_event_callback(Some(move |_ev: StreamEvent| {
            old.fetch_add(1, Ordering::SeqCst);
        }));

    plan_events(&[1]);
    stream.push_audio(&[0.0; 8], 16000, 1, 0).unwrap();
    assert_eq!(old_hits.load(Ordering::SeqCst), 1);

    let n = new_hits.clone();
    stream
        .session()
        .set_event_callback(Some(move |_ev: StreamEvent| {
            n.fetch_add(1, Ordering::SeqCst);
        }));

    plan_events(&[2, 3]);
    stream.push_audio(&[0.0; 8], 16000, 1, 8).unwrap();
    // 更换返回后旧回调计数冻结，新回调收后续事件。
    assert_eq!(old_hits.load(Ordering::SeqCst), 1);
    assert_eq!(new_hits.load(Ordering::SeqCst), 2);

    stream.finish().unwrap();
}

#[test]
fn process_error_salvages_events_and_keeps_next_clean() {
    let stream = mock_stream();
    stream.start(()).unwrap();

    // 本次 process 先分发两个事件，再返回底层错误。
    mock_plan_next_process(vec![event_json(1, "ev"), event_json(2, "ev")], true);
    let err = stream
        .push_audio(&[0.0; 8], 16000, 1, 0)
        .expect_err("底层错误应如实返回 Err");
    match err {
        Error::StreamingBlock { message, events } => {
            assert!(
                message.contains("process_audio"),
                "错误应如实描述: {message}"
            );
            // 报错前已产生的事件随错误抢救返回，未被静默丢弃。
            assert_eq!(events.len(), 2);
            assert_eq!(text_of(&events[0]), "ev-1");
            assert_eq!(text_of(&events[1]), "ev-2");
        }
        other => panic!("期望 StreamingBlock 错误，得到 {other:?}"),
    }

    // 下一块从空队列开始，不继承失败块事件。
    plan_events(&[3]);
    let ok = stream.push_audio(&[0.0; 8], 16000, 1, 8).unwrap();
    assert_eq!(ok.len(), 1);
    assert_eq!(text_of(&ok[0]), "ev-3");

    stream.finish().unwrap();
}

#[test]
fn push_after_finish_returns_error_not_panic() {
    let stream = mock_stream();
    stream.start(()).unwrap();
    stream.finish().unwrap();

    let err = stream.push_audio(&[0.0; 8], 16000, 1, 0);
    assert!(
        matches!(err, Err(Error::InvalidState(_))),
        "finish 后再 push 应是明确的 InvalidState 错误，得到 {err:?}"
    );
}

#[test]
fn push_before_start_returns_error() {
    let stream = mock_stream();
    let err = stream.push_audio(&[0.0; 8], 16000, 1, 0);
    assert!(matches!(err, Err(Error::InvalidState(_))));
}

#[test]
fn callback_panic_does_not_break_session() {
    let stream = mock_stream();
    stream.start(()).unwrap();

    let delivered = Arc::new(Mutex::new(Vec::<String>::new()));
    let d = delivered.clone();
    stream
        .session()
        .set_event_callback(Some(move |ev: StreamEvent| {
            let t = ev
                .partial_text
                .as_ref()
                .map(|x| x.text.clone())
                .unwrap_or_default();
            if t.ends_with("-2") {
                panic!("回调故意 panic");
            }
            d.lock().unwrap().push(t);
        }));

    plan_events(&[1]);
    stream.push_audio(&[0.0; 8], 16000, 1, 0).unwrap();
    plan_events(&[2]); // 该事件回调内 panic，应被捕获
    let _ = stream.push_audio(&[0.0; 8], 16000, 1, 8);
    plan_events(&[3]); // panic 后会话仍能继续处理
    stream.push_audio(&[0.0; 8], 16000, 1, 16).unwrap();

    let got = delivered.lock().unwrap().clone();
    assert_eq!(got, vec!["ev-1", "ev-3"]);

    stream.finish().unwrap();
}

#[test]
fn start_failure_leaves_round_untouched() {
    let stream = mock_stream();
    mock_fail_next_boundary();
    let err = stream.start(());
    assert!(matches!(err, Err(Error::Ffi(_))));
    // start 失败后阶段仍是 Idle，推送应被拒绝（而非进入运行态）。
    assert!(matches!(
        stream.push_audio(&[0.0; 8], 16000, 1, 0),
        Err(Error::InvalidState(_))
    ));
}

#[test]
fn process_audio_and_push_audio_share_block_lock_no_deadlock() {
    // 回归：在 StreamingSession 上交替使用底层 Session::process_audio 与
    // push_audio，二者共用同一路由块锁，不得重入死锁，且块事件互不串味。
    let stream = mock_stream();
    stream.start(()).unwrap();

    plan_events(&[1, 2]);
    // 底层入口：mock 的同步 out 为空，返回 Ok(None)，事件进收集器队列。
    let sync = stream
        .session()
        .process_audio(&[0.0; 8], 16000, 1, 0)
        .unwrap();
    assert!(sync.is_none());

    // 紧接 push_audio：上一块经 process_audio 排空的事件不残留。
    plan_events(&[3]);
    let block = stream.push_audio(&[0.0; 8], 16000, 1, 8).unwrap();
    assert_eq!(block.len(), 1);
    assert_eq!(text_of(&block[0]), "ev-3");

    stream.finish().unwrap();
}

/// 并发压测：一个线程持续 push，另一线程反复换回调，第三个周期性 reset/start。
///
/// `StreamingSession` 是 `Send + !Sync`（底层 C 句柄不支持并发共享），因此
/// 用 `Arc<Mutex<..>>` 在多线程间转移访问权：每个线程取锁后操作，模拟
/// “一个线程 push、另一个线程换回调 / reset”的真实串行竞争。全程保持
/// “存在有效回调”，验证每个被分发的事件恰好被接收一次，不重复不丢失
/// （Idle 窗口被拒绝的块不产生事件，不计入对账）。
#[test]
fn concurrent_push_swap_reset_exactly_once() {
    let stream = Arc::new(Mutex::new(mock_stream()));
    stream.lock().unwrap().start(()).unwrap();

    // 收集所有经回调到达的事件文本。
    let seen: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
    {
        let s = seen.clone();
        stream
            .lock()
            .unwrap()
            .session()
            .set_event_callback(Some(move |ev: StreamEvent| {
                if let Some(t) = ev.partial_text.as_ref() {
                    s.lock().unwrap().push(t.text.clone());
                }
            }));
    }

    let produced = Arc::new(AtomicUsize::new(0));
    let mut handles = Vec::new();

    // 生产者：每次 push 前排两个唯一事件，成功则计数。
    let producer = stream.clone();
    let prod = produced.clone();
    handles.push(thread::spawn(move || {
        let mut id = 0u32;
        for _ in 0..200 {
            plan_events(&[id, id + 1]);
            id += 2;
            let guard = producer.lock().unwrap();
            if guard.push_audio(&[0.0; 8], 16000, 1, id as i64).is_ok() {
                prod.fetch_add(2, Ordering::SeqCst);
            }
        }
    }));

    // 换回调线程：反复重装一个仍写入同一 seen 的回调，压测热替换互斥。
    let swapper = stream.clone();
    let seen2 = seen.clone();
    handles.push(thread::spawn(move || {
        for _ in 0..50 {
            let s = seen2.clone();
            swapper
                .lock()
                .unwrap()
                .session()
                .set_event_callback(Some(move |ev: StreamEvent| {
                    if let Some(t) = ev.partial_text.as_ref() {
                        s.lock().unwrap().push(t.text.clone());
                    }
                }));
            thread::sleep(Duration::from_micros(50));
        }
    }));

    // reset/start 线程。
    let cycler = stream.clone();
    handles.push(thread::spawn(move || {
        for _ in 0..5 {
            let guard = cycler.lock().unwrap();
            let _ = guard.reset();
            let _ = guard.start(());
            drop(guard);
            thread::sleep(Duration::from_micros(100));
        }
    }));

    for h in handles {
        h.join().unwrap();
    }

    let collected = seen.lock().unwrap().clone();
    let unique: std::collections::HashSet<_> = collected.iter().collect();
    assert_eq!(
        collected.len(),
        unique.len(),
        "存在重复投递: 总 {} 去重 {}",
        collected.len(),
        unique.len()
    );
    assert_eq!(
        collected.len(),
        produced.load(Ordering::SeqCst),
        "成功块产出的事件未被全部恰好收集一次"
    );
    assert!(!collected.is_empty(), "并发期间应成功处理若干块");
}
