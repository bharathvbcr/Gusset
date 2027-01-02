//! Pure-Rust chaos hammer and ThreadSanitizer canary (I1, I2, I4, R2, R9, R10).
//!
//! Replaces the old `tools/ci/tsan_shim/tsan_go_shim.c` workaround with a
//! pure-Rust chaos hammer that links directly against LLVM `libtsan` under
//! `RUSTFLAGS=-Zsanitizer=thread` with `-Zbuild-std --locked`.
//!
//! - `rust_hammer_tsan_canary`: when `GUSSET_TSAN_EXPECT_RACE=1`, re-executes
//!   itself with `GUSSET_TSAN_PLANT_RACE=1` and asserts that LLVM `libtsan`
//!   exits non-zero and prints `WARNING: ThreadSanitizer: data race`. Without
//!   `GUSSET_TSAN_EXPECT_RACE=1`, returns cleanly without executing UB.
//! - `rust_hammer_boundary_under_chaos`: exercises concurrent `gusset_handle_open`,
//!   `gusset_handle_ring`, `gusset_submit`, `gusset_take`, `gusset_buf_alloc`,
//!   `gusset_buf_free`, `gusset_cancel`, `gusset_cancel_all`, poison (diagnostic
//!   panic modes), `gusset_alloc_stats`, `gusset_drain_logs`, `gusset_handle_close`
//!   and `gusset_ring_release` across threads. Three handles in four complete
//!   through the shared-memory ring, as Go's do; the rest use the pipe alone.
//!   Every delivered result is compared with what its submitter expects, and the
//!   run fails below a floor of verified results on each path. Supports `GUSSET_HAMMER_SEED` (decimal `u64`) for deterministic
//!   workload replay and `GUSSET_STRESS` (e.g. `5m`, `30s`, `500ms`) for duration.

#![cfg(unix)]
#![allow(unsafe_code)]

use gusset::ffi::alloc::AllocStats;
use gusset::ffi::status::{
    FFI_ERR, FFI_KIND_CANCELED, FFI_KIND_DEADLINE_EXCEEDED, FFI_OK, FFI_PANIC, FFI_POISONED,
    FfiStatus,
};
use gusset::ffi::{
    gusset_alloc_stats, gusset_buf_alloc, gusset_buf_free, gusset_cancel, gusset_cancel_all,
    gusset_drain_logs, gusset_handle_close, gusset_handle_open, gusset_handle_ring,
    gusset_ring_release, gusset_status_free, gusset_submit, gusset_take,
};
use gusset::header::{
    CallHeader, GUSSET_FLAG_DIAGNOSTIC_ENGINE, GUSSET_FLAG_INLINE_COMPLETION,
    GUSSET_FLAG_INLINE_ERROR, GUSSET_FLAG_TAKE_COPY_OUT,
};
use gusset::pool::ring::{Ring, RingShared, Slot};
use gusset::pool::{
    Handle, INLINE_ERROR_FLAG, INLINE_RECORD_FLAG, INLINE_RESULT_MAX, TAKE_OWNED_FLAG,
};
use std::cell::UnsafeCell;
use std::collections::HashMap;
use std::process::Command;
use std::ptr;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering, fence};
use std::sync::{Arc, Barrier, Mutex, RwLock};
use std::thread;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

mod common;
use common::make_pipe;

const EXPECT_ENV: &str = "GUSSET_TSAN_EXPECT_RACE";
const PLANT_ENV: &str = "GUSSET_TSAN_PLANT_RACE";
const SEED_ENV: &str = "GUSSET_HAMMER_SEED";
const STRESS_ENV: &str = "GUSSET_STRESS";

struct SharedCell(UnsafeCell<usize>);
// SAFETY: intentionally unsynchronized for the TSan canary child process;
// only executed when `GUSSET_TSAN_PLANT_RACE=1` under `-Zsanitizer=thread`.
unsafe impl Sync for SharedCell {}

fn plant_data_race() {
    let cell = Arc::new(SharedCell(UnsafeCell::new(0)));
    let barrier = Arc::new(Barrier::new(2));

    let c1 = Arc::clone(&cell);
    let b1 = Arc::clone(&barrier);
    let t1 = thread::spawn(move || {
        b1.wait();
        for i in 1..=10_000usize {
            // SAFETY: deliberate unsynchronized write to trigger LLVM libtsan.
            unsafe {
                ptr::write_volatile(c1.0.get(), i);
            }
        }
    });

    let c2 = Arc::clone(&cell);
    let b2 = Arc::clone(&barrier);
    let t2 = thread::spawn(move || {
        b2.wait();
        let mut acc = 0usize;
        for _ in 1..=10_000usize {
            // SAFETY: deliberate unsynchronized read racing `t1`'s write.
            let v = unsafe { ptr::read_volatile(c2.0.get()) };
            acc = acc.wrapping_add(v);
        }
        std::hint::black_box(acc);
    });

    let _ = t1.join();
    let _ = t2.join();
}

#[test]
fn rust_hammer_tsan_canary() {
    if std::env::var(PLANT_ENV).as_deref() == Ok("1") {
        plant_data_race();
        return;
    }

    if std::env::var(EXPECT_ENV).as_deref() != Ok("1") {
        return;
    }

    let exe = match std::env::current_exe() {
        Ok(p) => p,
        Err(e) => panic!("failed to locate current test executable: {e}"),
    };

    let output = match Command::new(&exe)
        .arg("--exact")
        .arg("rust_hammer_tsan_canary")
        .arg("--nocapture")
        .env(PLANT_ENV, "1")
        .env_remove(EXPECT_ENV)
        .output()
    {
        Ok(o) => o,
        Err(e) => panic!("failed to spawn TSan canary child: {e}"),
    };

    let combined = format!(
        "{}\n{}",
        String::from_utf8_lossy(&output.stdout),
        String::from_utf8_lossy(&output.stderr)
    );

    assert!(
        !output.status.success(),
        "planted data race exited successfully under TSan; LLVM libtsan is not active.\noutput:\n{combined}"
    );
    assert!(
        combined.contains("WARNING: ThreadSanitizer: data race"),
        "child exited non-zero ({:?}) but did not emit 'WARNING: ThreadSanitizer: data race'.\noutput:\n{combined}",
        output.status
    );
}

/// Small deterministic PRNG (SplitMix64) so the chaos hammer needs no extra crate
/// dependencies and replays cleanly from `GUSSET_HAMMER_SEED`.
struct Rng {
    state: u64,
}

impl Rng {
    fn new(seed: u64, stream: u64) -> Self {
        let mut r = Self {
            state: seed ^ stream.wrapping_mul(0x9E37_79B9_7F4A_7C15),
        };
        let _ = r.next_u64();
        r
    }

    fn next_u64(&mut self) -> u64 {
        self.state = self.state.wrapping_add(0x9E37_79B9_7F4A_7C15);
        let mut z = self.state;
        z = (z ^ (z >> 30)).wrapping_mul(0xBF58_476D_1CE4_E5B9);
        z = (z ^ (z >> 27)).wrapping_mul(0x94D0_49BB_1331_11EB);
        z ^ (z >> 31)
    }

    fn range(&mut self, upper: u64) -> u64 {
        if upper == 0 {
            0
        } else {
            self.next_u64() % upper
        }
    }
}

fn parse_seed() -> u64 {
    match std::env::var(SEED_ENV) {
        Ok(v) if !v.is_empty() => match v.parse::<u64>() {
            Ok(seed) => seed,
            Err(e) => panic!("{SEED_ENV}={v:?} is not a valid decimal u64: {e}"),
        },
        _ => SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map(|d| d.as_nanos() as u64)
            .unwrap_or(0x5EED_CAFE_BABE_1234),
    }
}

fn parse_duration() -> Duration {
    let raw = match std::env::var(STRESS_ENV) {
        Ok(v) if !v.is_empty() => v,
        _ => return Duration::from_secs(1),
    };
    parse_go_duration(&raw).unwrap_or_else(|| {
        panic!("{STRESS_ENV}={raw:?} is not a valid duration (e.g. 5m, 30s, 500ms)")
    })
}

fn parse_go_duration(s: &str) -> Option<Duration> {
    if let Some(v) = s.strip_suffix("ms") {
        return v.parse::<u64>().ok().map(Duration::from_millis);
    }
    if let Some(v) = s.strip_suffix("us") {
        return v.parse::<u64>().ok().map(Duration::from_micros);
    }
    if let Some(v) = s.strip_suffix("ns") {
        return v.parse::<u64>().ok().map(Duration::from_nanos);
    }
    if let Some(v) = s.strip_suffix('s') {
        return v.parse::<u64>().ok().map(Duration::from_secs);
    }
    if let Some(v) = s.strip_suffix('m') {
        return v
            .parse::<u64>()
            .ok()
            .and_then(|m| m.checked_mul(60))
            .map(Duration::from_secs);
    }
    if let Some(v) = s.strip_suffix('h') {
        return v
            .parse::<u64>()
            .ok()
            .and_then(|h| h.checked_mul(3600))
            .map(Duration::from_secs);
    }
    None
}

/// Frees `st`'s message and returns it, for a failure report.
fn drain_status(st: &mut FfiStatus) -> String {
    let msg = if st.msg.is_null() {
        String::new()
    } else {
        // SAFETY: a non-null `msg` is Rust-owned and `msg_len` bytes long until freed below.
        let bytes = unsafe { std::slice::from_raw_parts(st.msg, st.msg_len) };
        String::from_utf8_lossy(bytes).into_owned()
    };
    // SAFETY: `st` was initialized by `FfiStatus::ok` or a `gusset_*` call.
    unsafe {
        gusset_status_free(st);
    }
    msg
}

/// What a submitted job must come back as.
#[derive(Debug)]
enum Want {
    Bytes(Vec<u8>),
    Panic,
}

/// What the reader was handed for a ticket.
#[derive(Debug)]
enum Got {
    Bytes(Vec<u8>),
    Cancelled,
    Panicked,
    Failed(String),
}

#[derive(Debug, PartialEq)]
enum Verdict {
    Verified { inline: bool },
    Cancelled,
    Poisoned,
    Bad(String),
}

#[derive(Debug)]
enum Side {
    Want(Want),
    Got { got: Got, inline: bool },
}

/// Pairs each ticket's expectation with its outcome, whichever arrives first.
///
/// A completion often beats `gusset_submit`'s return, so the submitter cannot
/// record what it expects in time; the side that arrives second judges.
#[derive(Default)]
struct Ledger {
    open: HashMap<u64, Side>,
}

impl Ledger {
    fn settle(&mut self, ticket: u64, side: Side) -> Option<Verdict> {
        let (want, got, inline) = match (self.open.remove(&ticket), side) {
            (None, side) => {
                self.open.insert(ticket, side);
                return None;
            }
            (Some(Side::Want(want)), Side::Got { got, inline })
            | (Some(Side::Got { got, inline }), Side::Want(want)) => (want, got, inline),
            (Some(first), second) => {
                return Some(Verdict::Bad(format!(
                    "ticket {ticket} seen twice: {first:?} then {second:?}"
                )));
            }
        };
        Some(match (want, got) {
            (_, Got::Cancelled) => Verdict::Cancelled,
            (_, Got::Failed(why)) => Verdict::Bad(format!("ticket {ticket}: {why}")),
            (Want::Panic, Got::Panicked) => Verdict::Poisoned,
            (Want::Bytes(want), Got::Bytes(got)) if want == got => Verdict::Verified { inline },
            (want, got) => Verdict::Bad(format!(
                "ticket {ticket}: want {want:.200?}, got {got:.200?}"
            )),
        })
    }

    /// Outcomes for tickets nobody submitted: a repeated or forged completion.
    fn orphans(&self) -> usize {
        self.open
            .values()
            .filter(|s| matches!(s, Side::Got { .. }))
            .count()
    }
}

/// One completion record (`gusset.h`, `GUSSET_INLINE_*`).
enum Record {
    /// Outcome is stored for `gusset_take`; ticket 0 is a wake token.
    Bare(u64),
    Inline(u64, Got),
}

/// Decodes the record at the front of `words` and the number of words it
/// spans, or `None` while it is incomplete.
fn decode(words: &[u64]) -> Option<(Record, usize)> {
    let word0 = *words.first()?;
    if word0 & INLINE_RECORD_FLAG == 0 {
        return Some((Record::Bare(word0), 1));
    }
    let word1 = *words.get(1)?;
    let ticket = word0 & !(INLINE_RECORD_FLAG | INLINE_ERROR_FLAG);
    let is_err = word0 & INLINE_ERROR_FLAG != 0;
    if !is_err && word1 >> 63 != 0 {
        return Some((Record::Inline(ticket, Got::Cancelled), 2));
    }
    let len = if is_err { word1 & 0xFFFF_FFFF } else { word1 } as usize;
    assert!(
        len <= INLINE_RESULT_MAX,
        "inline length {len} on ticket {ticket}"
    );
    let end = 2 + len.div_ceil(8);
    let mut data: Vec<u8> = words
        .get(2..end)?
        .iter()
        .flat_map(|w| w.to_ne_bytes())
        .collect();
    data.truncate(len);
    let got = if is_err {
        Got::Failed(String::from_utf8_lossy(&data).into_owned())
    } else {
        Got::Bytes(data)
    };
    Some((Record::Inline(ticket, got), end))
}

/// The reader's end of a completion ring: the consumer half of the protocol in
/// `gusset.h` (`GUSSET_RING_*`), as Go's ticketReader runs it.
struct RingReader {
    ring: *const Ring,
    slots: *const Slot,
    capacity: u64,
    head: u64,
}

// SAFETY: the ring is shared through atomics only, and this is its one reader.
unsafe impl Send for RingReader {}

impl RingReader {
    fn attach(raw: *mut Handle) -> Self {
        let mut ring: *const Ring = ptr::null();
        let mut shared: *const u8 = ptr::null();
        let mut slots: *const u8 = ptr::null();
        let mut capacity = 0u64;
        let mut st = FfiStatus::ok();
        // SAFETY: `raw` is a live handle and every out-pointer is writable.
        let rc = unsafe {
            gusset_handle_ring(
                raw,
                &mut ring,
                &mut shared,
                &mut slots,
                &mut capacity,
                &mut st,
            )
        };
        let msg = drain_status(&mut st);
        assert_eq!(rc, FFI_OK, "gusset_handle_ring: {msg}");
        assert!(!ring.is_null() && !slots.is_null() && capacity.is_power_of_two());
        Self {
            ring,
            slots: slots.cast(),
            capacity,
            head: 0,
        }
    }

    fn shared(&self) -> &RingShared {
        // SAFETY: the ring outlives the handle until `Drop` releases it.
        unsafe { &*self.ring }.shared()
    }

    fn slot(&self) -> &Slot {
        let at = (self.head & (self.capacity - 1)) as usize;
        // SAFETY: `at < capacity`, and the slots live as long as the ring.
        unsafe { &*self.slots.add(at) }
    }

    fn ready(&self) -> bool {
        self.slot().seq.load(Ordering::Acquire) == self.head.wrapping_add(1)
    }

    fn pop(&mut self) -> Option<Record> {
        if !self.ready() {
            return None;
        }
        let slot = self.slot();
        let words: Vec<u64> = slot
            .words
            .iter()
            .map(|w| w.load(Ordering::Relaxed))
            .collect();
        slot.seq
            .store(self.head.wrapping_add(self.capacity), Ordering::Release);
        self.head = self.head.wrapping_add(1);
        match decode(&words) {
            Some((rec, _)) => Some(rec),
            None => panic!("a ring slot held an incomplete record: {words:x?}"),
        }
    }
}

impl Drop for RingReader {
    fn drop(&mut self) {
        // SAFETY: from `gusset_handle_ring`, released once, after the last read.
        unsafe { gusset_ring_release(self.ring) };
    }
}

/// Shared FFI handle guarded by an `RwLock<bool>` so concurrent lanes can race
/// `gusset_submit`, `gusset_take`, `gusset_buf_alloc`, `gusset_buf_free`,
/// `gusset_cancel`, and `gusset_cancel_all` while `gusset_handle_close` waits
/// for in-flight FFI calls to exit before freeing `raw` (mirroring Go's `cgoMu`).
struct LiveHandle {
    raw: *mut Handle,
    rw: RwLock<bool>,
    poisoned: AtomicBool,
    ledger: Mutex<Ledger>,
    reader: Mutex<Option<thread::JoinHandle<()>>>,
    read_fd: i32,
    has_ring: bool,
    /// Accepted jobs whose completion has not been read, and its limit. At the
    /// pool size this is Go's permit rule (I4) and a ring never overflows; above
    /// it, completions also spill into the pipe.
    in_flight: AtomicU64,
    limit: u64,
    within_permits: bool,
    /// Steps taken on this handle, and the count from which one submits a panic. Counting
    /// per handle, not per draw, keeps the poisoned share small at any speed.
    steps: AtomicU64,
    panic_at: AtomicU64,
}

// SAFETY: `GussetHandle` is thread-safe per Gusset's FFI contract and `raw` is
// never dereferenced after `rw` transitions to `false` and `gusset_handle_close` runs.
unsafe impl Send for LiveHandle {}
// SAFETY: same as `Send`.
unsafe impl Sync for LiveHandle {}

/// Verified results each transport (pipe, ring) and delivery (taken, inline)
/// must reach before the run counts, and panics that must reach the reader.
const MIN_VERIFIED: u64 = 100;
const MIN_POISON_SEEN: u64 = 1;
/// How long past `GUSSET_STRESS` a slow machine may take to reach those floors.
const FLOOR_GRACE: Duration = Duration::from_secs(60);
/// How long a retired handle may take to deliver what it accepted. The longest
/// job sleeps 10 ms, so only a lost completion or a hang takes this long.
const DRAIN_LIMIT: Duration = Duration::from_secs(30);

#[derive(Default)]
struct HammerMetrics {
    ops: AtomicU64,
    /// Steps on a handle already known to be poisoned, where all work is refused.
    poisoned_ops: AtomicU64,
    accepted: AtomicU64,
    opens: AtomicU64,
    closes: AtomicU64,
    /// Byte-for-byte checked results, by `[has_ring][inline]`.
    verified: [[AtomicU64; 2]; 2],
    cancelled: AtomicU64,
    poison_seen: AtomicU64,
    overflow: AtomicU64,
    faults: AtomicU64,
    first_faults: Mutex<Vec<String>>,
}

impl HammerMetrics {
    fn fault(&self, what: String) {
        self.faults.fetch_add(1, Ordering::Relaxed);
        let mut first = self.first_faults.lock().unwrap_or_else(|e| e.into_inner());
        if first.len() < 10 {
            first.push(what);
        }
    }

    fn floors_met(&self) -> bool {
        self.poison_seen.load(Ordering::Relaxed) >= MIN_POISON_SEEN
            && self
                .verified
                .iter()
                .flatten()
                .all(|n| n.load(Ordering::Relaxed) >= MIN_VERIFIED)
    }
}

impl LiveHandle {
    fn settle(&self, ticket: u64, side: Side, metrics: &HammerMetrics) {
        let verdict = self
            .ledger
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .settle(ticket, side);
        match verdict {
            None => {}
            Some(Verdict::Verified { inline }) => {
                metrics.verified[usize::from(self.has_ring)][usize::from(inline)]
                    .fetch_add(1, Ordering::Relaxed);
            }
            Some(Verdict::Cancelled) => {
                metrics.cancelled.fetch_add(1, Ordering::Relaxed);
            }
            Some(Verdict::Poisoned) => {
                metrics.poison_seen.fetch_add(1, Ordering::Relaxed);
            }
            Some(Verdict::Bad(what)) => metrics.fault(what),
        }
    }

    /// Checks the code of a call that may only succeed, be refused by poison, or
    /// find the queue full.
    fn accepted(&self, what: &str, rc: i32, st: &mut FfiStatus, metrics: &HammerMetrics) -> bool {
        let msg = drain_status(st);
        match rc {
            FFI_OK => return true,
            FFI_POISONED => self.poisoned.store(true, Ordering::Release),
            // The queue holds pool_size units, so only a host past its permits
            // can fill it, and refusing that host is the contract.
            FFI_ERR if !self.within_permits && msg == "submission queue is full" => {
                thread::yield_now();
            }
            _ => metrics.fault(format!("{what} returned rc={rc}: {msg}")),
        }
        false
    }

    /// Submits `payload`, or `buffer_id` when it is not 0, unless the handle is
    /// at its in-flight limit. The caller holds the read side of `rw`.
    fn submit(
        &self,
        header: &CallHeader,
        payload: &[u8],
        buffer_id: u64,
        want: Want,
        metrics: &HammerMetrics,
    ) -> Option<u64> {
        if self.in_flight.fetch_add(1, Ordering::Relaxed) >= self.limit {
            self.in_flight.fetch_sub(1, Ordering::Relaxed);
            thread::yield_now();
            return None;
        }
        let mut ticket = 0u64;
        let mut st = FfiStatus::ok();
        // SAFETY: `raw` is open under the caller's guard; pointers are valid for the call.
        let rc = unsafe {
            gusset_submit(
                self.raw,
                header,
                payload.as_ptr(),
                payload.len(),
                buffer_id,
                &mut ticket,
                &mut st,
            )
        };
        if !self.accepted("gusset_submit", rc, &mut st, metrics) {
            self.in_flight.fetch_sub(1, Ordering::Relaxed);
            return None;
        }
        metrics.accepted.fetch_add(1, Ordering::Relaxed);
        self.settle(ticket, Side::Want(want), metrics);
        Some(ticket)
    }

    /// Frees `id`. The caller holds the read side of `rw`.
    fn free_buffer(&self, id: u64, metrics: &HammerMetrics) {
        let mut st = FfiStatus::ok();
        // SAFETY: `raw` is open under the caller's guard and `id` came from it.
        let rc = unsafe { gusset_buf_free(self.raw, id, &mut st) };
        self.accepted("gusset_buf_free", rc, &mut st, metrics);
    }
}

/// The single completion reader of one handle.
struct Reader {
    live: Arc<LiveHandle>,
    metrics: Arc<HammerMetrics>,
    ring: Option<RingReader>,
    pipe: Vec<u8>,
    scratch: [u8; 512],
    takes: u64,
}

impl Reader {
    fn run(mut self) {
        loop {
            // Read before the drain, so records published up to the close are seen.
            let open = *self.live.rw.read().unwrap_or_else(|e| e.into_inner());
            while let Some(rec) = self.ring.as_mut().and_then(RingReader::pop) {
                self.deliver(rec);
            }
            let eof = self.drain_pipe();
            if !open || eof {
                break;
            }
            self.park();
        }
        if let Some(ring) = &self.ring {
            let spilled = ring.shared().overflow.load(Ordering::SeqCst);
            self.metrics.overflow.fetch_add(spilled, Ordering::Relaxed);
            if self.live.within_permits && spilled != 0 {
                self.metrics.fault(format!(
                    "ring overflowed {spilled} times with at most pool_size jobs in flight (I4)"
                ));
            }
        }
    }

    /// Announces the park, re-checks the ring, then blocks on the pipe. The
    /// limit only lets the reader notice a close; it would also turn a lost
    /// wake into a delay, which the loom and ring unit tests cover instead.
    fn park(&self) {
        if let Some(ring) = &self.ring {
            ring.shared().waiting.fetch_or(1, Ordering::SeqCst);
            fence(Ordering::SeqCst);
        }
        if !self.ring.as_ref().is_some_and(RingReader::ready) {
            let mut pfd = libc::pollfd {
                fd: self.live.read_fd,
                events: libc::POLLIN,
                revents: 0,
            };
            // SAFETY: `pfd` is one valid pollfd for the duration of the call.
            unsafe { libc::poll(&mut pfd, 1, 50) };
        }
        if let Some(ring) = &self.ring {
            ring.shared().waiting.swap(0, Ordering::SeqCst);
        }
    }

    /// Delivers every whole record now in the pipe; true at end of file.
    fn drain_pipe(&mut self) -> bool {
        let mut buf = [0u8; 4096];
        let eof = loop {
            // SAFETY: reading into a valid stack buffer from a non-blocking pipe end.
            let n = unsafe { libc::read(self.live.read_fd, buf.as_mut_ptr().cast(), buf.len()) };
            if n <= 0 {
                break n == 0;
            }
            self.pipe.extend_from_slice(&buf[..n as usize]);
        };
        let words: Vec<u64> = self
            .pipe
            .as_chunks::<8>()
            .0
            .iter()
            .map(|w| u64::from_ne_bytes(*w))
            .collect();
        let mut at = 0;
        while let Some((rec, used)) = decode(&words[at..]) {
            at += used;
            self.deliver(rec);
        }
        self.pipe.drain(..at * 8);
        eof
    }

    fn deliver(&mut self, rec: Record) {
        let (ticket, got, inline) = match rec {
            Record::Bare(0) => {
                if self.ring.is_none() {
                    self.metrics.fault("wake token without a ring".to_string());
                }
                return;
            }
            Record::Bare(ticket) => match self.take(ticket) {
                Some(got) => (ticket, got, false),
                None => return,
            },
            Record::Inline(ticket, got) => (ticket, got, true),
        };
        self.live.in_flight.fetch_sub(1, Ordering::Relaxed);
        // A large result that finishes while the handle closes has no registry
        // left to go to. That error is right only on a closed handle.
        let got = match got {
            Got::Failed(why)
                if why == "handle is closed"
                    && !*self.live.rw.read().unwrap_or_else(|e| e.into_inner()) =>
            {
                Got::Cancelled
            }
            got => got,
        };
        if matches!(got, Got::Panicked) {
            self.live.poisoned.store(true, Ordering::Release);
        }
        self.live
            .settle(ticket, Side::Got { got, inline }, &self.metrics);
    }

    /// Collects a stored outcome, or `None` once the handle has closed.
    fn take(&mut self, ticket: u64) -> Option<Got> {
        let guard = self.live.rw.read().unwrap_or_else(|e| e.into_inner());
        if !*guard {
            return None;
        }
        self.takes += 1;
        // Alternate between offering a scratch buffer to copy into and not.
        let (mut out, mut len) = if self.takes.is_multiple_of(2) {
            (self.scratch.as_mut_ptr(), self.scratch.len())
        } else {
            (ptr::null_mut(), 0)
        };
        let mut buf_id = 0u64;
        let mut st = FfiStatus::ok();
        // SAFETY: `raw` is open while `guard` is held; all out-pointers are valid.
        let rc = unsafe {
            gusset_take(
                self.live.raw,
                ticket,
                &mut buf_id,
                &mut out,
                &mut len,
                &mut st,
            )
        };
        let kind = st.kind;
        let msg = drain_status(&mut st);
        Some(match rc {
            FFI_OK => {
                let bytes = if len == 0 {
                    Vec::new()
                } else {
                    // SAFETY: `out` is valid for `len` bytes until the free below.
                    unsafe { std::slice::from_raw_parts(out, len) }.to_vec()
                };
                if buf_id != 0 {
                    self.live
                        .free_buffer(buf_id & !TAKE_OWNED_FLAG, &self.metrics);
                }
                Got::Bytes(bytes)
            }
            FFI_PANIC => Got::Panicked,
            FFI_ERR if matches!(kind, FFI_KIND_CANCELED | FFI_KIND_DEADLINE_EXCEEDED) => {
                Got::Cancelled
            }
            _ => Got::Failed(format!("gusset_take rc={rc} kind={kind}: {msg}")),
        })
    }
}

fn open_live_handle(rng: &mut Rng, metrics: &Arc<HammerMetrics>) -> Arc<LiveHandle> {
    let pool_size = 1 + rng.range(4);
    // As the Go hammer does, leave one handle in four on the pipe alone.
    let has_ring = rng.range(4) != 0;
    let within_permits = rng.range(2) == 0;
    let limit = if within_permits {
        pool_size
    } else {
        2 * pool_size
    };
    let panic_at = if rng.range(4) == 0 {
        16 + rng.range(512)
    } else {
        u64::MAX
    };

    let (read_fd, write_fd) = make_pipe();
    // SAFETY: `read_fd` is ours; reads must not block the ring poll.
    let rc = unsafe { libc::fcntl(read_fd, libc::F_SETFL, libc::O_NONBLOCK) };
    assert_eq!(rc, 0, "F_SETFL O_NONBLOCK on the read end failed");
    let mut raw: *mut Handle = ptr::null_mut();
    let mut st = FfiStatus::ok();
    // SAFETY: `write_fd` is a valid pipe write end; `raw` and `st` are valid out-pointers.
    let rc = unsafe { gusset_handle_open(pool_size as u32, write_fd as usize, &mut raw, &mut st) };
    let msg = drain_status(&mut st);
    assert!(
        rc == FFI_OK && !raw.is_null(),
        "gusset_handle_open(pool_size={pool_size}) failed with rc={rc}: {msg}"
    );
    metrics.opens.fetch_add(1, Ordering::Relaxed);

    let live = Arc::new(LiveHandle {
        raw,
        rw: RwLock::new(true),
        poisoned: AtomicBool::new(false),
        ledger: Mutex::new(Ledger::default()),
        reader: Mutex::new(None),
        read_fd,
        has_ring,
        in_flight: AtomicU64::new(0),
        limit,
        within_permits,
        steps: AtomicU64::new(0),
        panic_at: AtomicU64::new(panic_at),
    });
    let reader = Reader {
        live: Arc::clone(&live),
        metrics: Arc::clone(metrics),
        ring: has_ring.then(|| RingReader::attach(raw)),
        pipe: Vec::new(),
        scratch: [0; 512],
        takes: 0,
    };
    *live.reader.lock().unwrap_or_else(|e| e.into_inner()) =
        Some(thread::spawn(move || reader.run()));
    live
}

/// Waits for every accepted job's completion to be read. New steps must no
/// longer reach `live`. A completion that never comes is a lost one (I4).
fn drain_live_handle(live: &LiveHandle, metrics: &HammerMetrics) {
    let deadline = Instant::now() + DRAIN_LIMIT;
    while live.in_flight.load(Ordering::Relaxed) != 0 {
        if Instant::now() >= deadline {
            metrics.fault(format!(
                "{} accepted jobs had no completion after {DRAIN_LIMIT:?} (I4)",
                live.in_flight.load(Ordering::Relaxed)
            ));
            return;
        }
        thread::sleep(Duration::from_micros(200));
    }
}

fn close_live_handle(live: &LiveHandle, metrics: &HammerMetrics) {
    {
        let mut guard = live.rw.write().unwrap_or_else(|e| e.into_inner());
        if !*guard {
            return;
        }
        *guard = false;
        let mut st = FfiStatus::ok();
        // SAFETY: `live.raw` is exclusively owned for close under the write lock.
        let rc = unsafe { gusset_handle_close(live.raw, &mut st) };
        let msg = drain_status(&mut st);
        if rc != FFI_OK {
            metrics.fault(format!("gusset_handle_close returned rc={rc}: {msg}"));
        }
    }
    metrics.closes.fetch_add(1, Ordering::Relaxed);
    let reader = live.reader.lock().unwrap_or_else(|e| e.into_inner()).take();
    if let Some(Err(payload)) = reader.map(thread::JoinHandle::join) {
        std::panic::resume_unwind(payload);
    }
    let orphans = live
        .ledger
        .lock()
        .unwrap_or_else(|e| e.into_inner())
        .orphans();
    if orphans != 0 {
        metrics.fault(format!(
            "{orphans} completions for tickets nobody submitted"
        ));
    }
    // SAFETY: `read_fd` is owned by `LiveHandle` and the reader thread has exited.
    unsafe {
        libc::close(live.read_fd);
    }
}

/// A diagnostic echo (mode 0) of `len` bytes, at least one.
fn echo_payload(rng: &mut Rng, len: usize) -> Vec<u8> {
    let mut payload: Vec<u8> = (0..len).map(|_| rng.next_u64() as u8).collect();
    payload[0] = 0;
    payload
}

fn run_chaos_step(live: &LiveHandle, rng: &mut Rng, metrics: &HammerMetrics) {
    let guard = live.rw.read().unwrap_or_else(|e| e.into_inner());
    if !*guard {
        return;
    }
    metrics.ops.fetch_add(1, Ordering::Relaxed);
    if live.poisoned.load(Ordering::Acquire) {
        metrics.poisoned_ops.fetch_add(1, Ordering::Relaxed);
    }

    let mut header = CallHeader {
        flags: GUSSET_FLAG_DIAGNOSTIC_ENGINE,
        ..Default::default()
    };
    if rng.range(2) == 0 {
        header.flags |= GUSSET_FLAG_TAKE_COPY_OUT;
    }
    // Go always asks for inline records; a C host may not.
    if rng.range(4) != 0 {
        header.flags |= GUSSET_FLAG_INLINE_COMPLETION | GUSSET_FLAG_INLINE_ERROR;
    }

    if live.steps.fetch_add(1, Ordering::Relaxed) >= live.panic_at.load(Ordering::Relaxed) {
        // Diagnostic modes 1, 2 and 3 panic and poison the handle. Every step
        // tries until one gets under the limit. Do not retry here: the reader
        // needs `rw` to free a place, and a waiting close would keep it out.
        let payload = [1 + rng.range(3) as u8];
        if live
            .submit(&header, &payload, 0, Want::Panic, metrics)
            .is_some()
        {
            live.panic_at.store(u64::MAX, Ordering::Relaxed);
        }
        return;
    }

    match rng.range(64) {
        // Echo of a copied input, sometimes raced by a cancel. Half fit inline.
        0..=31 => {
            let max = if rng.range(2) == 0 { 80 } else { 4096 };
            let len = 1 + rng.range(max) as usize;
            let payload = echo_payload(rng, len);
            let want = Want::Bytes(payload.clone());
            let ticket = live.submit(&header, &payload, 0, want, metrics);
            if let Some(ticket) = ticket.filter(|_| rng.range(8) == 0) {
                let mut st = FfiStatus::ok();
                // SAFETY: `live.raw` is open under `guard`.
                let rc = unsafe { gusset_cancel(live.raw, ticket, &mut st) };
                live.accepted("gusset_cancel", rc, &mut st, metrics);
            }
        }
        // A Rust-owned buffer, submitted three times in four and then freed: a
        // job still running keeps its own reference.
        32..=61 => {
            let len = 1 + rng.range(8192) as usize;
            let mut id = 0u64;
            let mut buf: *mut u8 = ptr::null_mut();
            let mut st = FfiStatus::ok();
            // SAFETY: `live.raw` is open under `guard`; out pointers are valid.
            let rc = unsafe { gusset_buf_alloc(live.raw, len, &mut id, &mut buf, &mut st) };
            if !live.accepted("gusset_buf_alloc", rc, &mut st, metrics) {
                return;
            }
            if rng.range(4) != 0 {
                let payload = echo_payload(rng, len);
                // SAFETY: `buf` is valid for `len` writable bytes and not yet submitted.
                unsafe { ptr::copy_nonoverlapping(payload.as_ptr(), buf, len) };
                live.submit(&header, &[], id, Want::Bytes(payload), metrics);
            }
            live.free_buffer(id, metrics);
        }
        // Cooperative sleep whose 1 ms deadline may expire before it starts.
        62 => {
            header.timeout_ns = 1_000_000;
            live.submit(&header, &[5, 1], 0, Want::Bytes(vec![5, 0]), metrics);
        }
        // `gusset_cancel_all`, `gusset_alloc_stats`, and `gusset_drain_logs`
        _ => {
            let mut st = FfiStatus::ok();
            // SAFETY: `live.raw` is open under `guard`.
            let rc = unsafe { gusset_cancel_all(live.raw, &mut st) };
            live.accepted("gusset_cancel_all", rc, &mut st, metrics);
            std::hint::black_box(live_bytes());
            let mut log_buf = [0u8; 256];
            let mut written = 0usize;
            // SAFETY: `log_buf` and `written` are valid writable pointers.
            unsafe {
                gusset_drain_logs(log_buf.as_mut_ptr(), log_buf.len(), &mut written);
            }
        }
    }
}

fn live_bytes() -> usize {
    let mut stats = AllocStats::default();
    // SAFETY: `stats` is a valid writable `AllocStats`.
    unsafe {
        gusset_alloc_stats(&mut stats);
    }
    stats.live_bytes
}

#[test]
fn rust_hammer_ledger_catches_planted_faults() {
    let echo = |b: &[u8]| Side::Want(Want::Bytes(b.to_vec()));
    let got = |got| Side::Got { got, inline: true };
    // Either order must reach the same verdict: a completion may arrive first.
    for want_first in [true, false] {
        let judge = |want: Side, got: Side| {
            let mut l = Ledger::default();
            let (a, b) = if want_first { (want, got) } else { (got, want) };
            assert_eq!(l.settle(7, a), None);
            let v = l.settle(7, b);
            assert_eq!(l.orphans(), 0);
            v
        };
        let bytes = |b: &[u8]| got(Got::Bytes(b.to_vec()));
        assert_eq!(
            judge(echo(&[0, 1]), bytes(&[0, 1])),
            Some(Verdict::Verified { inline: true })
        );
        assert_eq!(
            judge(echo(&[0]), got(Got::Cancelled)),
            Some(Verdict::Cancelled)
        );
        assert_eq!(
            judge(Side::Want(Want::Panic), got(Got::Panicked)),
            Some(Verdict::Poisoned)
        );
        for (want, bad) in [
            (echo(&[0, 1]), bytes(&[0, 2])),
            (echo(&[0, 1]), bytes(&[0])),
            (echo(&[0]), got(Got::Panicked)),
            (echo(&[0]), got(Got::Failed("lost".to_string()))),
            (Side::Want(Want::Panic), bytes(&[1])),
        ] {
            let v = judge(want, bad);
            assert!(matches!(v, Some(Verdict::Bad(_))), "not caught: {v:?}");
        }
    }
    let mut l = Ledger::default();
    assert_eq!(l.settle(9, got(Got::Cancelled)), None);
    assert_eq!(l.orphans(), 1, "a completion nobody submitted");
    assert!(matches!(
        l.settle(9, got(Got::Cancelled)),
        Some(Verdict::Bad(_))
    ));
}

#[test]
fn rust_hammer_boundary_under_chaos() {
    let seed = parse_seed();
    let dur = parse_duration();
    eprintln!("rust-hammer: GUSSET_HAMMER_SEED={seed} GUSSET_STRESS={dur:?}");

    const SLOTS: usize = 3;
    const LANES_PER_SLOT: usize = 4;

    let baseline = live_bytes();
    let metrics = Arc::new(HammerMetrics::default());
    let stop = Arc::new(AtomicBool::new(false));
    let mut slots: Vec<Arc<RwLock<Arc<LiveHandle>>>> = Vec::with_capacity(SLOTS);
    for i in 0..SLOTS {
        let mut r = Rng::new(seed, i as u64);
        slots.push(Arc::new(RwLock::new(open_live_handle(&mut r, &metrics))));
    }

    let mut handles = Vec::new();
    for (si, slot) in slots.iter().enumerate() {
        for lane in 0..LANES_PER_SLOT {
            let slot_c = Arc::clone(slot);
            let stop_c = Arc::clone(&stop);
            let metrics_c = Arc::clone(&metrics);
            let mut rng = Rng::new(seed, 1000 + (si * LANES_PER_SLOT + lane) as u64);
            handles.push(thread::spawn(move || {
                while !stop_c.load(Ordering::Relaxed) {
                    let live = Arc::clone(&slot_c.read().unwrap_or_else(|e| e.into_inner()));
                    run_chaos_step(&live, &mut rng, &metrics_c);
                    if live.poisoned.load(Ordering::Acquire) {
                        // Keep probing the refusals, but leave the CPU to live handles.
                        thread::sleep(Duration::from_millis(1));
                    }
                }
            }));
        }

        // Churn thread: periodically replaces and closes the live handle,
        // or replaces immediately when a panic poisoned it.
        let slot_c = Arc::clone(slot);
        let stop_c = Arc::clone(&stop);
        let metrics_c = Arc::clone(&metrics);
        let mut rng = Rng::new(seed, 9000 + si as u64);
        handles.push(thread::spawn(move || {
            while !stop_c.load(Ordering::Relaxed) {
                let wait_ms = 10 + rng.range(40);
                let wake_at = Instant::now() + Duration::from_millis(wait_ms);
                while Instant::now() < wake_at && !stop_c.load(Ordering::Relaxed) {
                    let poisoned = slot_c
                        .read()
                        .unwrap_or_else(|e| e.into_inner())
                        .poisoned
                        .load(Ordering::Acquire);
                    if poisoned {
                        break;
                    }
                    thread::sleep(Duration::from_millis(2));
                }
                if stop_c.load(Ordering::Relaxed) {
                    break;
                }
                let fresh = open_live_handle(&mut rng, &metrics_c);
                let old = {
                    let mut w = slot_c.write().unwrap_or_else(|e| e.into_inner());
                    std::mem::replace(&mut *w, fresh)
                };
                // Close half with jobs in flight, and half once drained.
                if rng.range(2) == 0 {
                    drain_live_handle(&old, &metrics_c);
                }
                close_live_handle(&old, &metrics_c);
            }
        }));
    }

    thread::sleep(dur);
    let give_up = Instant::now() + FLOOR_GRACE;
    while !metrics.floors_met() && Instant::now() < give_up {
        thread::sleep(Duration::from_millis(10));
    }
    stop.store(true, Ordering::Release);

    for h in handles {
        if let Err(e) = h.join() {
            std::panic::resume_unwind(e);
        }
    }
    for slot in slots {
        let live = Arc::clone(&slot.read().unwrap_or_else(|e| e.into_inner()));
        drain_live_handle(&live, &metrics);
        close_live_handle(&live, &metrics);
    }

    let get = |n: &AtomicU64| n.load(Ordering::Relaxed);
    let (ops, poisoned_ops) = (get(&metrics.ops), get(&metrics.poisoned_ops));
    let (opens, closes) = (get(&metrics.opens), get(&metrics.closes));
    let verified = metrics.verified.each_ref().map(|t| t.each_ref().map(get));
    let replay = format!("replay: GUSSET_HAMMER_SEED={seed} GUSSET_STRESS={dur:?}");
    eprintln!(
        "rust-hammer: done ops={ops} poisoned_ops={poisoned_ops} accepted={} opens={opens} \
         closes={closes} verified pipe/ring x taken/inline={verified:?} cancelled={} \
         poison_seen={} ring_overflow={}",
        get(&metrics.accepted),
        get(&metrics.cancelled),
        get(&metrics.poison_seen),
        get(&metrics.overflow),
    );
    let first = metrics
        .first_faults
        .lock()
        .unwrap_or_else(|e| e.into_inner());
    assert_eq!(
        get(&metrics.faults),
        0,
        "chaos hammer faults, first {first:#?}; {replay}"
    );
    assert_eq!(
        opens, closes,
        "every opened handle must be closed; {replay}"
    );
    assert_eq!(
        live_bytes(),
        baseline,
        "Rust live bytes must return to their baseline (I1); {replay}"
    );
    assert!(
        metrics.floors_met(),
        "want at least {MIN_VERIFIED} verified results on each path and {MIN_POISON_SEEN} \
         panic; got {verified:?} and {}; {replay}",
        get(&metrics.poison_seen)
    );
    assert!(
        poisoned_ops * 2 < ops,
        "{poisoned_ops} of {ops} steps only hit an already poisoned handle; {replay}"
    );
}
