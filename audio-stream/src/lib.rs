//! # audio-stream
//!
//! 纯 Rust 的流式事件路由核心，**不依赖任何 C/FFI 或模型权重**。
//!
//! 它解决流式语音识别（或任意“分块送入输入、逐窗口产出事件”的场景）中的
//! 三类事件归属问题：
//!
//! 1. **回调热替换**：同一会话上更换回调后，旧回调在更换返回后绝不被再次
//!    调用；更换瞬间正在执行的回调允许跑完，但其后续事件不会再投递给已被
//!    替换的收集方。
//! 2. **轮次隔离**：每次 `start` / `reset` 开启一个新“轮次”（generation），
//!    新一轮的事件进入全新队列，上一轮残留事件不可能混入新一轮结果。
//! 3. **panic 安全**：回调内部 panic 会被捕获，会话仍可继续处理后续输入，
//!    既不丢事件也不重复投递。
//!
//! ## 核心机制
//!
//! - 所有路由状态由一把 `Mutex` 保护，事件分发与回调替换互斥，从结构上
//!   保证“一个事件在分发瞬间只可能命中一个有效回调”，即**恰好一次**归属。
//! - 每轮持有独立的 `Arc<Mutex<Vec<E>>>` 队列；`reset`/`start` 用新队列
//!   替换旧队列，旧队列即被“封口”，仍持有旧 `Arc` 的在途块只能排空旧事件，
//!   永远读不到新一轮事件。
//! - 块执行（`run_block`）由另一把 `block_lock` 串行化，保证每块的
//!   “清空 → 处理 → 排空”不会被其他块穿插；底层报错时该块已产生的事件
//!   随错误一并返回，不静默丢弃、也不计入下一块。
//!
//! 泛型参数 `E` 是事件类型（在上层 crate 中即 `audio_cpp::StreamEvent`）。

use std::panic::{AssertUnwindSafe, catch_unwind};
use std::sync::{Arc, Mutex, PoisonError};

/// 一轮事件队列的共享句柄类型别名。
pub type RoundQueue<E> = Arc<Mutex<Vec<E>>>;
/// 用户回调的箱型类型别名（只收事件）。
type UserCallback<E> = Box<dyn FnMut(&E) + Send>;
/// 收集器回调的箱型类型别名（收事件 + 当前轮队列）。
type CollectorCallback<E> = Box<dyn FnMut(&E, &RoundQueue<E>) + Send>;

/// 流式会话的生命周期阶段。
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Phase {
    /// 尚未 `start`，或已 `reset` 回到初始态。
    Idle,
    /// 已 `start`，正在流式处理。
    Running,
    /// 已 `finish`，结束态；再推送块将得到 [`RouteError::InvalidState`]。
    Finished,
}

/// 路由层错误。
#[derive(Debug)]
pub enum RouteError<E> {
    /// 在非法生命周期阶段调用了方法（如 `finish` 之后再推送块、未 `start`
    /// 就推送块）。携带可读原因，**不 panic**。
    InvalidState(String),

    /// 轮次边界（start / reset / finish）上的底层调用失败。状态不变，
    /// 不携带事件（边界调用本身不产事件）。
    Ffi(String),

    /// 一块输入的底层处理失败（对应 `push_audio` 返回 `Err`）。
    ///
    /// 该块在报错前**已经产生的事件**随错误一起返回（`events`），调用方
    /// 既能通过本错误、也能通过此前的回调观察到它们；这些事件不会被静默
    /// 丢弃，也不会被算作下一块的事件。
    Block {
        /// 底层错误的如实描述。
        message: String,
        /// 该块已产生、随错误抢救回来的事件。
        events: Vec<E>,
    },
}

impl<E> std::fmt::Display for RouteError<E> {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            RouteError::InvalidState(msg) => write!(f, "流式会话状态非法: {msg}"),
            RouteError::Ffi(msg) => write!(f, "底层调用失败: {msg}"),
            RouteError::Block { message, events } => write!(
                f,
                "底层处理失败: {message}（该块已产生 {} 个事件，随错误返回）",
                events.len()
            ),
        }
    }
}

impl<E: std::fmt::Debug> std::error::Error for RouteError<E> {}

/// 一块输入处理成功后的产出。
#[derive(Debug)]
pub struct BlockOutcome<T, E> {
    /// 底层工作的返回值（如同步返回的单个事件，调用方可忽略）。
    pub value: T,
    /// 该块触发、经回调收集到的全部事件（恰好属于本块）。
    pub events: Vec<E>,
}

/// 回调的两种形态。
enum CallbackKind<E> {
    /// 直接用户回调：只接收事件本身（对应底层 `Session` 的单回调模式）。
    User(UserCallback<E>),
    /// 收集器回调：接收事件与“当前轮队列”，由其把事件压入对应轮次
    /// （对应 `StreamingSession` 的内部收集器）。
    Collector(CollectorCallback<E>),
}

/// 一个已安装的回调槽。
struct CallbackSlot<E> {
    kind: CallbackKind<E>,
}

/// 一轮流式任务的状态：代次 + 该轮专属事件队列。
struct RoundState<E> {
    /// 单调递增的轮次代次，便于诊断与断言；真正的隔离靠队列身份（Arc）。
    generation: u64,
    /// 本轮事件队列；轮次切换时整体替换，旧 Arc 即被封口。
    queue: RoundQueue<E>,
}

impl<E> RoundState<E> {
    fn fresh(generation: u64) -> Self {
        Self {
            generation,
            queue: Arc::new(Mutex::new(Vec::new())),
        }
    }
}

impl<E> Inner<E> {
    /// 构造第 0 代、空闲、无回调的初始状态。
    fn initial() -> Self {
        Self {
            phase: Phase::Idle,
            generation: 0,
            round: RoundState::fresh(0),
            callback: None,
            round_queue_sealed_generations: Vec::new(),
        }
    }
}

/// 路由核心的可变状态（全部在一把锁内）。
struct Inner<E> {
    phase: Phase,
    generation: u64,
    round: RoundState<E>,
    callback: Option<CallbackSlot<E>>,
    /// 已被封口（reset）的轮次代次记录，仅用于测试与诊断。
    round_queue_sealed_generations: Vec<u64>,
}

/// 流式事件路由器。
///
/// 通常以 `Arc<EventRouter<E>>` 形式共享：FFI 回调（或假事件源）持有一个
/// 克隆用于 [`EventRouter::dispatch`]，会话方法持有另一个用于轮次/块管理。
pub struct EventRouter<E> {
    /// 路由状态锁：保护 phase/generation/round/callback，并在回调执行期间
    /// 持续持有，使回调替换与事件分发天然互斥。
    inner: Mutex<Inner<E>>,
    /// 块串行锁：把“清空队列 → 跑一块 → 排空队列”以及轮次边界串行化，
    /// 保证并发 push 时每块事件精确归属、轮次切换不与在途块穿插。
    block_lock: Mutex<()>,
}

// 便捷的毒锁取用法：毒锁仅意味着某次 panic 发生在锁内；本模块所有用户
// 回调 panic 都在 catch_unwind 内截停、不会污染锁，这里仅做防御性处理。
fn lock<T>(m: &Mutex<T>) -> std::sync::MutexGuard<'_, T> {
    m.lock().unwrap_or_else(PoisonError::into_inner)
}

impl<E: Clone + Send + 'static> EventRouter<E> {
    /// 创建一个处于 [`Phase::Idle`]、第 0 代、无回调的路由器。
    #[must_use]
    pub fn new() -> Arc<Self> {
        Arc::new(Self {
            inner: Mutex::new(Inner::initial()),
            block_lock: Mutex::new(()),
        })
    }

    /// 当前生命周期阶段。
    #[must_use]
    pub fn phase(&self) -> Phase {
        lock(&self.inner).phase
    }

    /// 当前轮次代次（每次 start/reset 递增）。
    #[must_use]
    pub fn generation(&self) -> u64 {
        lock(&self.inner).generation
    }

    /// 安装/替换“用户回调”（只收事件）。传 `None` 清除。
    ///
    /// 该方法返回后，旧回调保证不再被任何线程调用：替换与事件分发共用
    /// 路由锁，若替换时有回调正在执行，本方法会阻塞至其跑完；随后旧回调
    /// 箱在锁内被释放，后续分发只能命中新回调。
    pub fn set_user_callback<F>(&self, cb: Option<F>)
    where
        F: FnMut(E) + Send + 'static,
    {
        let mut inner = lock(&self.inner);
        inner.callback = cb.map(|f| {
            // 适配 FnMut(E) -> FnMut(&E)：事件类型 E 为 Clone，
            // 收集器场景需要在投递后仍持有事件，故统一按引用分发。
            let mut f = f;
            let boxed: Box<dyn FnMut(&E) + Send> = Box::new(move |ev: &E| f(ev.clone()));
            CallbackSlot {
                kind: CallbackKind::User(boxed),
            }
        });
    }

    /// 安装/替换“收集器回调”（收事件 + 当前轮队列）。传 `None` 清除。
    ///
    /// 与 [`Self::set_user_callback`] 同样具备热替换安全保证。
    pub fn set_collector_callback<F>(&self, cb: Option<F>)
    where
        F: FnMut(E, &Arc<Mutex<Vec<E>>>) + Send + 'static,
    {
        let mut inner = lock(&self.inner);
        inner.callback = cb.map(|f| {
            let mut f = f;
            let boxed: CollectorCallback<E> =
                Box::new(move |ev: &E, q: &RoundQueue<E>| f(ev.clone(), q));
            CallbackSlot {
                kind: CallbackKind::Collector(boxed),
            }
        });
    }

    /// 清除当前回调（无论其形态）。
    pub fn clear_callback(&self) {
        lock(&self.inner).callback = None;
    }

    /// 投递一个事件。
    ///
    /// 路由锁内快照当前轮队列与回调，并在锁内完成调用，因此：
    /// - 无回调时事件被直接丢弃（计数上不归属于任何收集方）；
    /// - 有且仅有一个有效回调被调用一次，不重复；
    /// - 回调 panic 被捕获，锁不中毒，后续事件照常分发。
    ///
    /// 回调内不得回调本路由器的任何方法（否则死锁），这与上层文档约定一致。
    pub fn dispatch(&self, event: E) {
        let mut inner = lock(&self.inner);
        // 在同一把锁内克隆当前轮队列 Arc，保证“事件代次”与“队列身份”一致，
        // 不会出现新代次事件写进旧队列的错配。
        let queue = inner.round.queue.clone();
        let Some(slot) = inner.callback.as_mut() else {
            return;
        };
        // catch_unwind 在锁内截停 panic：unwind 不会穿过 Mutex，锁不中毒，
        // 会话可继续处理后续事件；该事件已交付一次（即便回调 panic），
        // 不会重投，因此也不会重复。
        let _ = catch_unwind(AssertUnwindSafe(|| match &mut slot.kind {
            CallbackKind::User(f) => f(&event),
            CallbackKind::Collector(f) => f(&event, &queue),
        }));
    }

    /// 轮次边界：开启新一轮并进入 [`Phase::Running`]（对应 `start`）。
    ///
    /// `ffi` 是底层 start 调用；只有它成功后才切换轮次与阶段，失败则状态
    /// 原样保留并返回 [`RouteError::Ffi`]。
    ///
    /// # Errors
    ///
    /// 底层 `ffi` 返回错误时透传为 [`RouteError::Ffi`]，且不改变轮次/阶段。
    pub fn start_round(
        &self,
        ffi: impl FnOnce() -> Result<(), String>,
    ) -> Result<(), RouteError<E>> {
        let _block = lock(&self.block_lock);
        ffi().map_err(RouteError::Ffi)?;
        let mut inner = lock(&self.inner);
        inner.generation += 1;
        inner.round = RoundState::fresh(inner.generation);
        inner.phase = Phase::Running;
        Ok(())
    }

    /// 轮次边界：封口当前轮、换新队列并回到 [`Phase::Idle`]（对应 `reset`）。
    ///
    /// 先执行底层 reset，成功后才封口旧轮；旧队列中尚未排空的事件随旧
    /// Arc 与本路由器脱钩，新一轮事件绝无可能进入上一轮的收集结果。
    ///
    /// # Errors
    ///
    /// 底层 `ffi` 返回错误时透传为 [`RouteError::Ffi`]，且不封口当前轮。
    pub fn reset_round(
        &self,
        ffi: impl FnOnce() -> Result<(), String>,
    ) -> Result<(), RouteError<E>> {
        let _block = lock(&self.block_lock);
        ffi().map_err(RouteError::Ffi)?;
        let mut inner = lock(&self.inner);
        let sealed = inner.round.generation;
        inner.generation += 1;
        // 记录被封口的代次，便于测试断言“旧队列不再被写入”。
        inner.round_queue_sealed_generations.push(sealed);
        inner.round = RoundState::fresh(inner.generation);
        inner.phase = Phase::Idle;
        Ok(())
    }

    /// 轮次边界：进入 [`Phase::Finished`]（对应 `finish`）。
    ///
    /// 必须在 [`Phase::Running`] 调用，否则返回 [`RouteError::InvalidState`]。
    /// 底层 `ffi` 成功后才落定结束态，并把其返回值透传给调用方。
    ///
    /// # Errors
    ///
    /// 非 [`Phase::Running`] 时返回 [`RouteError::InvalidState`]；底层 `ffi`
    /// 失败时返回 [`RouteError::Ffi`]，且不进入结束态。
    pub fn finish_round<T>(
        &self,
        ffi: impl FnOnce() -> Result<T, String>,
    ) -> Result<T, RouteError<E>> {
        let _block = lock(&self.block_lock);
        {
            let inner = lock(&self.inner);
            if inner.phase != Phase::Running {
                return Err(RouteError::InvalidState(format!(
                    "finish 要求会话处于 running 状态，当前为 {:?}",
                    inner.phase
                )));
            }
        }
        let value = ffi().map_err(RouteError::Ffi)?;
        lock(&self.inner).phase = Phase::Finished;
        Ok(value)
    }

    /// 处理一块输入（对应 `push_audio`）。
    ///
    /// 仅在 [`Phase::Running`] 可用，否则返回 [`RouteError::InvalidState`]
    /// （例如 `finish` 之后再推送，得到明确错误而非 panic）。
    ///
    /// 流程在块串行锁保护下完成：快照当前轮队列 → 清空 → 执行 `work`
    /// （期间经 [`Self::dispatch`] 产生的事件都进入该队列）→ 排空。
    /// `work` 失败时，已收集事件随 [`RouteError::Block`] 返回，不丢不串。
    ///
    /// # Errors
    ///
    /// 非 [`Phase::Running`] 时返回 [`RouteError::InvalidState`]；`work`
    /// 失败时返回携带该块已产生事件的 [`RouteError::Block`]。
    pub fn run_block<T>(
        &self,
        work: impl FnOnce() -> Result<T, String>,
    ) -> Result<BlockOutcome<T, E>, RouteError<E>> {
        let _block = lock(&self.block_lock);
        let queue = {
            let inner = lock(&self.inner);
            if inner.phase != Phase::Running {
                return Err(RouteError::InvalidState(format!(
                    "推送音频要求会话处于 running 状态，当前为 {:?}",
                    inner.phase
                )));
            }
            inner.round.queue.clone()
        };

        // 清空空队列：块串行锁保证没有其他块在并发读写同一队列。
        lock(&queue).clear();

        match work() {
            Ok(value) => {
                let events = lock(&queue).drain(..).collect();
                Ok(BlockOutcome { value, events })
            }
            Err(message) => {
                // 抢救该块报错前已产生的事件：随错误返回，绝不静默丢弃，
                // 也不留在队列里污染下一块（队列已被 drain 空）。
                let events = lock(&queue).drain(..).collect();
                Err(RouteError::Block { message, events })
            }
        }
    }
}

impl<E: Clone + Send + 'static> Default for EventRouter<E> {
    fn default() -> Self {
        // 直接构造一个未包 Arc 的实例（Arc::new 语义见 new）。
        Self {
            inner: Mutex::new(Inner::initial()),
            block_lock: Mutex::new(()),
        }
    }
}

#[cfg(test)]
mod tests {
    #![allow(clippy::unwrap_used, clippy::expect_used)]
    use super::*;
    use std::collections::HashSet;
    use std::sync::atomic::{AtomicUsize, Ordering};
    use std::thread;

    /// 构造一个简单整数事件的路由器 + 收集器回调，模拟 StreamingSession。
    fn router_with_collector() -> Arc<EventRouter<u32>> {
        let router = EventRouter::<u32>::new();
        router.set_collector_callback(Some(|ev: u32, q: &Arc<Mutex<Vec<u32>>>| {
            q.lock().unwrap().push(ev);
        }));
        router
    }

    #[test]
    fn block_collects_only_its_own_events() {
        let router = router_with_collector();
        router.start_round(|| Ok(())).unwrap();

        let r = router.clone();
        let out = r
            .run_block(|| {
                r.dispatch(1);
                r.dispatch(2);
                Ok::<(), String>(())
            })
            .unwrap();
        assert_eq!(out.events, vec![1, 2]);

        let r2 = router.clone();
        let out2 = r2
            .run_block(|| {
                r2.dispatch(3);
                Ok::<(), String>(())
            })
            .unwrap();
        assert_eq!(out2.events, vec![3]);
        // 上一块事件没有残留进下一块。
        assert_ne!(out2.events, vec![1, 2, 3]);
    }

    #[test]
    fn swapped_out_callback_never_called_after_return() {
        let router = EventRouter::<u32>::new();
        let old_hits = Arc::new(AtomicUsize::new(0));
        let new_hits = Arc::new(AtomicUsize::new(0));
        let old = old_hits.clone();
        router.set_user_callback(Some(move |_ev: u32| {
            old.fetch_add(1, Ordering::SeqCst);
        }));
        router.start_round(|| Ok(())).unwrap();
        router.dispatch(10);
        assert_eq!(old_hits.load(Ordering::SeqCst), 1);

        let n = new_hits.clone();
        router.set_user_callback(Some(move |_ev: u32| {
            n.fetch_add(1, Ordering::SeqCst);
        }));
        // 更换返回后，多次事件只能命中新回调。
        router.dispatch(11);
        router.dispatch(12);
        assert_eq!(old_hits.load(Ordering::SeqCst), 1);
        assert_eq!(new_hits.load(Ordering::SeqCst), 2);

        router.clear_callback();
        router.dispatch(13);
        assert_eq!(new_hits.load(Ordering::SeqCst), 2);
    }

    #[test]
    fn reset_seals_old_round_events() {
        let router = router_with_collector();
        router.start_round(|| Ok(())).unwrap();
        let r = router.clone();
        let first = r
            .run_block(|| {
                r.dispatch(100);
                Ok::<(), String>(())
            })
            .unwrap();
        assert_eq!(first.events, vec![100]);
        let gen_after_first = router.generation();

        router.reset_round(|| Ok(())).unwrap();
        assert_eq!(router.phase(), Phase::Idle);
        assert!(router.generation() > gen_after_first);

        router.start_round(|| Ok(())).unwrap();
        let r2 = router.clone();
        let second = r2
            .run_block(|| {
                r2.dispatch(200);
                Ok::<(), String>(())
            })
            .unwrap();
        // 新一轮只含新事件，上一轮 100 不混入。
        assert_eq!(second.events, vec![200]);
    }

    #[test]
    fn block_error_returns_salvaged_events_and_keeps_next_clean() {
        let router = router_with_collector();
        router.start_round(|| Ok(())).unwrap();
        let r = router.clone();
        let err = r
            .run_block(|| {
                r.dispatch(1);
                r.dispatch(2);
                Err::<(), String>("boom".to_owned())
            })
            .unwrap_err();
        match err {
            RouteError::Block { message, events } => {
                assert_eq!(message, "boom");
                // 报错前已产生的事件随错误返回，未被静默丢弃。
                assert_eq!(events, vec![1, 2]);
            }
            other => panic!("期望 Block 错误，得到 {other:?}"),
        }

        // 下一块从空队列开始，不继承失败块的事件。
        let r2 = router.clone();
        let ok = r2
            .run_block(|| {
                r2.dispatch(3);
                Ok::<(), String>(())
            })
            .unwrap();
        assert_eq!(ok.events, vec![3]);
    }

    #[test]
    fn push_after_finish_is_error_not_panic() {
        let router = router_with_collector();
        // 未 start 直接推送：Idle 拒绝。
        let r = router.clone();
        assert!(matches!(
            r.run_block(|| Ok::<(), String>(())),
            Err(RouteError::InvalidState(_))
        ));

        router.start_round(|| Ok(())).unwrap();
        router.finish_round(|| Ok::<(), String>(())).unwrap();
        assert_eq!(router.phase(), Phase::Finished);
        let r2 = router.clone();
        let err = r2.run_block(|| Ok::<(), String>(())).unwrap_err();
        assert!(matches!(err, RouteError::InvalidState(_)));
    }

    #[test]
    fn callback_panic_does_not_lose_or_duplicate_events() {
        let router = EventRouter::<u32>::new();
        let delivered = Arc::new(Mutex::new(Vec::<u32>::new()));
        let d = delivered.clone();
        let call_count = Arc::new(AtomicUsize::new(0));
        let cc = call_count.clone();
        router.set_user_callback(Some(move |ev: u32| {
            cc.fetch_add(1, Ordering::SeqCst);
            if ev == 2 {
                panic!("用户回调故意 panic");
            }
            d.lock().unwrap().push(ev);
        }));
        router.start_round(|| Ok(())).unwrap();

        router.dispatch(1);
        router.dispatch(2); // panic 被捕获
        router.dispatch(3); // 会话仍能继续

        assert_eq!(call_count.load(Ordering::SeqCst), 3); // 每个事件恰好一次
        assert_eq!(*delivered.lock().unwrap(), vec![1, 3]);
        assert_eq!(router.phase(), Phase::Running);
    }

    #[test]
    fn concurrent_push_reset_each_event_once() {
        // 该压测全程保持“始终存在一个有效收集器”，因此不存在“无回调时刻”，
        // 用以验证：并发 push 与 reset/start 竞争下，每个事件恰好被一个有效
        // 回调接收一次，不重复不丢失。回调热替换的“旧回调替换后不再被调用”
        // 由 swapped_out_callback_never_called_after_return 确定性覆盖。
        let router = Arc::new(EventRouter::<u32>::new());
        let seen: Arc<Mutex<Vec<u32>>> = Arc::new(Mutex::new(Vec::new()));
        // 实际成功分发的事件总数（dispatch 进入路由且回调在位）。
        let dispatched = Arc::new(AtomicUsize::new(0));
        let s = seen.clone();
        let d = dispatched.clone();
        // 收集器全程不更换：压测块串行锁与轮次隔离，而非回调窗口。
        router.set_collector_callback(Some(move |ev: u32, q: &Arc<Mutex<Vec<u32>>>| {
            q.lock().unwrap().push(ev);
            s.lock().unwrap().push(ev);
            d.fetch_add(1, Ordering::SeqCst);
        }));
        router.start_round(|| Ok(())).unwrap();

        const N: u32 = 500;
        let mut handles = Vec::new();

        // 生产者线程：持续串行推送块，每块 dispatch 两个唯一事件。
        // 注意：reset 与 start 之间存在 Idle 窗口，此刻 run_block 会以
        // InvalidState 被拒绝（块未执行、无事件产生）——这是正确语义。
        // 因此对账以“实际分发数”为准，而非尝试的块数。
        let producer = router.clone();
        let produced = Arc::new(AtomicUsize::new(0));
        let prod_count = produced.clone();
        handles.push(thread::spawn(move || {
            let mut base = 0u32;
            while base < N {
                let r = producer.clone();
                let b = base;
                if r.run_block(|| {
                    r.dispatch(b);
                    r.dispatch(b + 1);
                    Ok::<(), String>(())
                })
                .is_ok()
                {
                    prod_count.fetch_add(2, Ordering::SeqCst);
                }
                base += 2;
            }
        }));

        // reset/start 线程：周期性开新轮次（块串行锁保证不与在途块穿插）。
        let cycler = router.clone();
        handles.push(thread::spawn(move || {
            for _ in 0..5 {
                let _ = cycler.reset_round(|| Ok(()));
                let _ = cycler.start_round(|| Ok(()));
            }
        }));

        for h in handles {
            h.join().unwrap();
        }

        // 块串行锁 + 始终在位的有效回调：每个实际分发的事件恰好被接收一次，
        // 无重复、无丢失。Idle 窗口被拒绝的块不计入（它们本就没产生事件）。
        let collected: Vec<u32> = seen.lock().unwrap().clone();
        let unique: HashSet<u32> = collected.iter().copied().collect();
        assert_eq!(
            collected.len(),
            unique.len(),
            "存在重复投递: 总数 {} 去重后 {}",
            collected.len(),
            unique.len()
        );
        assert_eq!(
            collected.len(),
            dispatched.load(Ordering::SeqCst),
            "收集数与分发数不一致（存在丢失或重复）"
        );
        assert_eq!(
            collected.len(),
            produced.load(Ordering::SeqCst),
            "成功块产出的事件未被全部收集"
        );
        assert!(!collected.is_empty(), "并发过程中应至少成功处理若干块");
    }

    #[test]
    fn concurrent_swap_never_calls_old_after_return_under_contention() {
        // 热替换与持续分发并发：替换返回后，旧回调计数必须冻结。
        let router = Arc::new(EventRouter::<u32>::new());
        let old_hits = Arc::new(AtomicUsize::new(0));
        let stop = Arc::new(std::sync::atomic::AtomicBool::new(false));

        let old = old_hits.clone();
        router.set_user_callback(Some(move |_ev: u32| {
            old.fetch_add(1, Ordering::SeqCst);
        }));
        router.start_round(|| Ok(())).unwrap();

        // 分发线程：在替换前后持续打事件。
        let dispatcher = router.clone();
        let stop_d = stop.clone();
        let dh = thread::spawn(move || {
            let mut i = 0u32;
            while !stop_d.load(Ordering::SeqCst) {
                dispatcher.dispatch(i);
                i = i.wrapping_add(1);
            }
        });

        // 让旧回调先收一批，再替换。
        thread::yield_now();
        let new_hits = Arc::new(AtomicUsize::new(0));
        let n = new_hits.clone();
        router.set_user_callback(Some(move |_ev: u32| {
            n.fetch_add(1, Ordering::SeqCst);
        }));
        let frozen = old_hits.load(Ordering::SeqCst);

        // 替换返回后再持续分发，旧回调计数不得增长。
        for _ in 0..1000 {
            router.dispatch(u32::MAX);
        }
        stop.store(true, Ordering::SeqCst);
        dh.join().unwrap();

        assert_eq!(
            old_hits.load(Ordering::SeqCst),
            frozen,
            "替换返回后旧回调仍被调用"
        );
        assert!(
            new_hits.load(Ordering::SeqCst) >= 1000,
            "新回调应收到后续事件"
        );
    }

    #[test]
    fn start_failure_leaves_state_untouched() {
        let router = router_with_collector();
        let gen_before = router.generation();
        let err = router.start_round(|| Err("nope".to_owned())).unwrap_err();
        assert!(matches!(err, RouteError::Ffi(_)));
        assert_eq!(router.generation(), gen_before);
        assert_eq!(router.phase(), Phase::Idle);
    }
}
