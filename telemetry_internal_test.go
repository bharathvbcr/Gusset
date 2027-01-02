package gusset

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

func TestTelemetry_FlagOffPerformsZeroSlotWrites(t *testing.T) {
	h, err := Open(WithPoolSize(2), WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	s := h.state
	if s.callFlags&ffi.FlagTelemetry != 0 {
		t.Fatalf("FlagTelemetry must be clear when WithCallObserver is unset; got flags=%#x", s.callFlags)
	}
	if !s.ring.Attached() {
		t.Fatal("expected completion ring to be attached")
	}

	sentinel := ffi.SlotTelemetry{
		QueueDelayNS: 0xDEADBEEFCAFEBABE,
		ExecNS:       0x1122334455667788,
		WorkerID:     0xABCD1234,
		OutcomeFlags: 0x5678EF01,
	}
	for i := uint64(0); i < s.ring.Capacity; i++ {
		s.ring.SetTelemetryForTest(i, sentinel)
	}

	// Run enough calls to wrap through every ring slot multiple times.
	ctx := context.Background()
	for i := 0; i < int(s.ring.Capacity)*3; i++ {
		out, err := h.Call(ctx, []byte{0, byte(i)})
		if err != nil {
			t.Fatalf("Call %d failed: %v", i, err)
		}
		if len(out) != 2 || out[1] != byte(i) {
			t.Fatalf("Call %d unexpected output: %v", i, out)
		}
	}

	for i := uint64(0); i < s.ring.Capacity; i++ {
		if got := s.ring.Telemetry(i, s.ring.Capacity-1); got != sentinel {
			t.Fatalf("slot %d telemetry modified with the flag off: %+v", i, got)
		}
	}
}

func TestTelemetry_NilObserverClearsFlag(t *testing.T) {
	h, err := Open(
		WithPoolSize(1),
		WithDiagnosticEngine(),
		WithCallObserver(func(CallStats) { t.Error("unexpected observer call") }),
		WithCallObserver(nil),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	if h.state.callFlags&ffi.FlagTelemetry != 0 {
		t.Fatalf("WithCallObserver(nil) must clear FlagTelemetry; got %#x", h.state.callFlags)
	}
	if _, err := h.Call(context.Background(), []byte{0, 1}); err != nil {
		t.Fatalf("Call: %v", err)
	}
}

func TestTelemetry_ObserverReceivesTimingsOutcomesAndGauges(t *testing.T) {
	var mu sync.Mutex
	observed := make(map[uint64]CallStats)
	obsCh := make(chan CallStats, 32)

	h, err := Open(
		WithPoolSize(2),
		WithDiagnosticEngine(),
		WithBufferBudget(4096),
		WithCallObserver(func(st CallStats) {
			mu.Lock()
			observed[st.Ticket] = st
			mu.Unlock()
			obsCh <- st
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	if h.state.callFlags&ffi.FlagTelemetry == 0 {
		t.Fatalf("FlagTelemetry must be set when WithCallObserver is configured")
	}

	waitObs := func() CallStats {
		t.Helper()
		select {
		case st := <-obsCh:
			return st
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for CallStats observation")
			return CallStats{}
		}
	}

	ctx := context.Background()

	// Allocate a live buffer so BufBytes gauge is non-zero during calls.
	buf, err := h.NewBuffer(256)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	defer buf.Free()

	// 1. Small inline OK call.
	out, err := h.Call(ctx, []byte{0, 42})
	if err != nil || len(out) != 2 || out[1] != 42 {
		t.Fatalf("inline Call: out=%v err=%v", out, err)
	}
	st := waitObs()
	if !st.TelemetryAvailable {
		t.Fatal("expected TelemetryAvailable=true on ring completion")
	}
	if st.Err != nil {
		t.Fatalf("expected nil Err, got %v", st.Err)
	}
	if st.OutcomeFlags != (TelemetryOutcomeOK | TelemetryOutcomeInline) {
		t.Fatalf("inline outcome flags = %#x, want %#x", st.OutcomeFlags, TelemetryOutcomeOK|TelemetryOutcomeInline)
	}
	if st.WorkerID >= 2 {
		t.Fatalf("unexpected WorkerID %d for pool size 2", st.WorkerID)
	}
	if st.BufBytes < 256 {
		t.Fatalf("BufBytes gauge = %d, want >= 256", st.BufBytes)
	}
	if st.Poisoned {
		t.Fatal("expected Poisoned=false before any panic")
	}

	// 2. Non-inline OK call (> InlineResultMax bytes).
	largeIn := make([]byte, 128)
	largeIn[0] = 0 // diagnostic echo
	out, err = h.Call(ctx, largeIn)
	if err != nil || len(out) != 128 {
		t.Fatalf("non-inline Call: len=%d err=%v", len(out), err)
	}
	st = waitObs()
	if !st.TelemetryAvailable {
		t.Fatal("expected TelemetryAvailable=true on non-inline ring completion")
	}
	if st.OutcomeFlags != TelemetryOutcomeOK {
		t.Fatalf("non-inline outcome flags = %#x, want %#x", st.OutcomeFlags, TelemetryOutcomeOK)
	}

	// 3. Error call (unregistered nonzero opcode; its message fits inline in the
	// 80-byte completion record).
	_, err = h.Call(ContextWithOpcode(ctx, 99999), []byte{0})
	if err == nil {
		t.Fatal("expected error for unregistered opcode")
	}
	st = waitObs()
	if !st.TelemetryAvailable {
		t.Fatal("expected TelemetryAvailable=true on error completion")
	}
	if st.Err == nil {
		t.Fatal("expected non-nil CallStats.Err on error completion")
	}
	wantErrFlags := TelemetryOutcomeErr | TelemetryOutcomeInline
	if st.OutcomeFlags != wantErrFlags {
		t.Fatalf("error outcome flags = %#x, want %#x", st.OutcomeFlags, wantErrFlags)
	}

	// 4. Uncollected gauge: Submit without Wait, observe Uncollected >= 1, then collect.
	t1, err := h.Submit(ctx, []byte{0, 1})
	if err != nil {
		t.Fatalf("Submit 1: %v", err)
	}
	st1 := waitObs()
	if st1.Uncollected < 1 {
		t.Fatalf("expected Uncollected >= 1 after unawaited Submit, got %d", st1.Uncollected)
	}
	if _, err := h.Wait(ctx, t1); err != nil {
		t.Fatalf("Wait 1: %v", err)
	}

	// 4b. A deadline that expires inside the engine (mode 5 polls ctx.check()).
	// Nobody waits on the ticket until it has completed, so Go never cancels it
	// and only Rust's own deadline can stop the job.
	unwaitedCtx, unwaitedCancel := context.WithTimeout(ctx, 15*time.Millisecond)
	defer unwaitedCancel()
	t2, err := h.Submit(unwaitedCtx, []byte{5})
	if err != nil {
		t.Fatalf("Submit mode 5: %v", err)
	}
	st = waitObs()
	if !st.TelemetryAvailable {
		t.Fatal("expected TelemetryAvailable=true on deadline completion")
	}
	deadlineFlags := TelemetryOutcomeCancelled | TelemetryOutcomeDeadline | TelemetryOutcomeInline
	if st.OutcomeFlags != deadlineFlags {
		t.Fatalf("deadline outcome flags = %#x, want %#x", st.OutcomeFlags, deadlineFlags)
	}
	if _, err := h.Wait(ctx, t2); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait mode 5: %v, want context.DeadlineExceeded", err)
	}

	// 4c. A waiting caller also cancels the ticket when its context expires, and
	// either signal can reach the engine first: the deadline bit may be absent,
	// the cancelled bit may not.
	waitedCtx, waitedCancel := context.WithTimeout(ctx, 15*time.Millisecond)
	defer waitedCancel()
	_, err = h.Call(waitedCtx, []byte{5})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Call mode 5: %v, want context.DeadlineExceeded", err)
	}
	st = waitObs()
	if !st.TelemetryAvailable {
		t.Fatal("expected TelemetryAvailable=true on cancelled completion")
	}
	cancelledFlags := TelemetryOutcomeCancelled | TelemetryOutcomeInline
	if st.OutcomeFlags != cancelledFlags && st.OutcomeFlags != deadlineFlags {
		t.Fatalf("waited deadline outcome flags = %#x, want %#x or %#x",
			st.OutcomeFlags, cancelledFlags, deadlineFlags)
	}

	// 5. Panic call sets OutcomeFlags = TelemetryOutcomePanic and Poisoned = true.
	_, err = h.Call(ctx, []byte{1})
	if !errors.Is(err, ErrPanic) {
		t.Fatalf("expected ErrPanic, got %v", err)
	}
	st = waitObs()
	if !st.TelemetryAvailable {
		t.Fatal("expected TelemetryAvailable=true on panic completion")
	}
	if st.OutcomeFlags != TelemetryOutcomePanic {
		t.Fatalf("panic outcome flags = %#x, want %#x", st.OutcomeFlags, TelemetryOutcomePanic)
	}
	if !st.Poisoned {
		t.Fatal("expected Poisoned=true after panic")
	}
	if !errors.Is(st.Err, ErrPanic) {
		t.Fatalf("expected CallStats.Err to match ErrPanic, got %v", st.Err)
	}
}

func TestTelemetry_PipeOnlyMarksTelemetryUnavailableButDeliversGauges(t *testing.T) {
	obsCh := make(chan CallStats, 8)
	h, err := Open(
		WithPoolSize(1),
		WithDiagnosticEngine(),
		WithBufferBudget(4096),
		withPipeOnly(),
		WithCallObserver(func(st CallStats) {
			obsCh <- st
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	buf, err := h.NewBuffer(128)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	defer buf.Free()

	out, err := h.Call(context.Background(), []byte{0, 9})
	if err != nil || len(out) != 2 || out[1] != 9 {
		t.Fatalf("Call: out=%v err=%v", out, err)
	}

	select {
	case st := <-obsCh:
		if st.TelemetryAvailable {
			t.Fatal("expected TelemetryAvailable=false on pipe completion")
		}
		if st.QueueDelay != 0 || st.ExecDuration != 0 || st.WorkerID != 0 || st.OutcomeFlags != 0 {
			t.Fatalf("expected zero Rust telemetry fields on pipe completion, got %+v", st)
		}
		if st.BufBytes < 128 {
			t.Fatalf("expected BufBytes >= 128 on pipe completion, got %d", st.BufBytes)
		}
		if st.Err != nil {
			t.Fatalf("expected nil Err, got %v", st.Err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pipe completion observation")
	}
}

func TestTelemetry_ObserverPanicDoesNotKillDrainPipe(t *testing.T) {
	var calls atomic.Int32
	h, err := Open(
		WithPoolSize(1),
		WithDiagnosticEngine(),
		WithCallObserver(func(CallStats) {
			if calls.Add(1) == 1 {
				panic("observer boom")
			}
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	ctx := context.Background()
	for i := range 3 {
		out, err := h.Call(ctx, []byte{0, byte(i)})
		if err != nil || len(out) != 2 || out[1] != byte(i) {
			t.Fatalf("Call %d after observer panic failed: out=%v err=%v", i, out, err)
		}
	}
	// Call can return before the observer runs for it: the result is handed over
	// first. A drainPipe the panic killed would never reach 3.
	for deadline := time.Now().Add(10 * time.Second); calls.Load() < 3 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("observer invoked %d times, want 3", got)
	}
}

func TestTelemetry_SerialInFlightIsZeroAndInlineSpillDurationIsZero(t *testing.T) {
	obsCh := make(chan CallStats, 64)
	h, err := Open(
		WithPoolSize(2),
		WithDiagnosticEngine(),
		WithCallObserver(func(st CallStats) {
			obsCh <- st
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	waitObs := func() CallStats {
		t.Helper()
		select {
		case st := <-obsCh:
			return st
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for CallStats observation")
			return CallStats{}
		}
	}

	ctx := context.Background()
	for i := range 20 {
		out, err := h.Call(ctx, []byte{0, byte(i)})
		if err != nil || len(out) != 2 || out[1] != byte(i) {
			t.Fatalf("Call %d: out=%v err=%v", i, out, err)
		}
		st := waitObs()
		if st.InFlight != 0 {
			t.Fatalf("serial Call %d: InFlight = %d, want 0", i, st.InFlight)
		}
		if st.SpillDuration != 0 {
			t.Fatalf("serial inline Call %d: SpillDuration = %v, want 0", i, st.SpillDuration)
		}
	}

	// Verify CallBuffer and Submit also report SpillDuration == 0.
	inBuf, err := h.NewBuffer(64 << 10)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	defer inBuf.Free()
	inBuf.Bytes()[0] = 0
	outBuf, err := h.CallBuffer(ctx, inBuf)
	if err != nil {
		t.Fatalf("CallBuffer: %v", err)
	}
	defer outBuf.Free()
	st := waitObs()
	if st.InFlight != 0 {
		t.Fatalf("serial CallBuffer: InFlight = %d, want 0", st.InFlight)
	}
	if st.SpillDuration != 0 {
		t.Fatalf("CallBuffer: SpillDuration = %v, want 0", st.SpillDuration)
	}

	tk, err := h.Submit(ctx, []byte{0, 7})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	st = waitObs()
	if st.InFlight != 0 {
		t.Fatalf("serial Submit: InFlight = %d, want 0", st.InFlight)
	}
	if st.SpillDuration != 0 {
		t.Fatalf("Submit: SpillDuration = %v, want 0", st.SpillDuration)
	}
	if _, err := h.Wait(ctx, tk); err != nil {
		t.Fatalf("Wait: %v", err)
	}

	h.state.mu.Lock()
	pc := h.state.pendingCollect
	h.state.mu.Unlock()
	if pc != 0 {
		t.Fatalf("pendingCollect = %d after all collections, want 0", pc)
	}
}

func TestTelemetry_SpillDurationAndTotalDurationOnCallBytes(t *testing.T) {
	obsCh := make(chan CallStats, 16)
	h, err := Open(
		WithPoolSize(2),
		WithDiagnosticEngine(),
		WithCallObserver(func(st CallStats) {
			obsCh <- st
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	waitObs := func() CallStats {
		t.Helper()
		select {
		case st := <-obsCh:
			return st
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for CallStats observation")
			return CallStats{}
		}
	}

	ctx := context.Background()
	for _, size := range []int{64 << 10, 1 << 20, 4 << 20} {
		in := make([]byte, size)
		in[0] = 0 // diagnostic echo
		in[size-1] = 0x5A

		out, err := h.CallBytes(ctx, in)
		if err != nil {
			t.Fatalf("CallBytes(%d): %v", size, err)
		}
		if len(out) != size || out[size-1] != 0x5A {
			t.Fatalf("CallBytes(%d): len=%d last=%#x", size, len(out), out[len(out)-1])
		}

		st := waitObs()
		if st.InFlight != 0 {
			t.Fatalf("CallBytes(%d): InFlight = %d, want 0", size, st.InFlight)
		}
		if st.SpillDuration <= 0 {
			t.Fatalf("CallBytes(%d): SpillDuration = %v, want > 0", size, st.SpillDuration)
		}
		if st.TotalDuration < st.SpillDuration+st.SemWait {
			t.Fatalf("CallBytes(%d): TotalDuration (%v) < SpillDuration (%v) + SemWait (%v)",
				size, st.TotalDuration, st.SpillDuration, st.SemWait)
		}
	}
}

func TestTelemetry_PendingCollectBackToBackAndConcurrent(t *testing.T) {
	obsCh := make(chan CallStats, 16)
	h, err := Open(
		WithPoolSize(2),
		WithDiagnosticEngine(),
		WithCallObserver(func(st CallStats) {
			obsCh <- st
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	s := h.state
	const t1, t2 uint64 = 1_000_001, 1_000_002
	ch1 := make(chan callResult, 1)
	ch2 := make(chan callResult, 1)

	// Simulate two concurrent waited calls finishing back to back before
	// either waiter runs collectLocked.
	s.sem <- struct{}{}
	s.sem <- struct{}{}
	now := time.Now()
	s.mu.Lock()
	s.semTickets[t1] = struct{}{}
	s.semTickets[t2] = struct{}{}
	s.pending[t1] = ch1
	s.pending[t2] = ch2
	s.callTimings[t1] = callTiming{start: now}
	s.callTimings[t2] = callTiming{start: now}
	s.mu.Unlock()

	s.deliver(t1, callResult{data: []byte{1}}, 0, slotTelemetry{}, false)
	st1 := <-obsCh
	if st1.InFlight != 1 {
		t.Fatalf("first back-to-back completion: InFlight = %d, want 1", st1.InFlight)
	}

	s.deliver(t2, callResult{data: []byte{2}}, 0, slotTelemetry{}, false)
	st2 := <-obsCh
	if st2.InFlight != 0 {
		t.Fatalf("second back-to-back completion: InFlight = %d, want 0", st2.InFlight)
	}

	s.mu.Lock()
	if s.pendingCollect != 2 {
		s.mu.Unlock()
		t.Fatalf("pendingCollect = %d before collection, want 2", s.pendingCollect)
	}
	s.collectLocked(t1)
	if s.pendingCollect != 1 {
		s.mu.Unlock()
		t.Fatalf("pendingCollect = %d after collecting t1, want 1", s.pendingCollect)
	}
	s.collectLocked(t2)
	if s.pendingCollect != 0 {
		s.mu.Unlock()
		t.Fatalf("pendingCollect = %d after collecting t2, want 0", s.pendingCollect)
	}
	s.mu.Unlock()

	// Concurrent live load across multiple goroutines (mixing inline and spilled
	// calls) under -race: InFlight must never reach poolSize, and pendingCollect
	// must settle back to 0.
	const poolSize = 4
	const workers = 8
	const callsPerWorker = 25
	var maxObservedInFlight atomic.Int64
	var observedCount atomic.Int64

	h2, err := Open(
		WithPoolSize(poolSize),
		WithDiagnosticEngine(),
		WithCallObserver(func(st CallStats) {
			observedCount.Add(1)
			for {
				cur := maxObservedInFlight.Load()
				if int64(st.InFlight) <= cur {
					break
				}
				if maxObservedInFlight.CompareAndSwap(cur, int64(st.InFlight)) {
					break
				}
			}
		}),
	)
	if err != nil {
		t.Fatalf("Open h2: %v", err)
	}
	defer h2.Close()

	spillPayload := make([]byte, 8<<10)
	spillPayload[0] = 0
	var wg sync.WaitGroup
	ctx := context.Background()
	for g := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range callsPerWorker {
				var err error
				if (id+i)%4 == 0 {
					_, err = h2.CallBytes(ctx, spillPayload)
				} else {
					_, err = h2.Call(ctx, []byte{0, byte(i)})
				}
				if err != nil {
					t.Errorf("worker %d call %d: %v", id, i, err)
					return
				}
			}
		}(g)
	}
	wg.Wait()

	wantObs := int64(workers * callsPerWorker)
	for deadline := time.Now().Add(5 * time.Second); observedCount.Load() < wantObs && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	if got := observedCount.Load(); got != wantObs {
		t.Fatalf("observed %d calls, want %d", got, wantObs)
	}
	if got := maxObservedInFlight.Load(); got >= poolSize {
		t.Fatalf("max observed InFlight = %d, want < poolSize (%d)", got, poolSize)
	}
	h2.state.mu.Lock()
	pc := h2.state.pendingCollect
	h2.state.mu.Unlock()
	if pc != 0 {
		t.Fatalf("h2 pendingCollect = %d after drain, want 0", pc)
	}
}

func TestTelemetry_PendingObserveReportsZeroInFlightAndSpillDuration(t *testing.T) {
	obsCh := make(chan CallStats, 8)
	h, err := Open(
		WithPoolSize(2),
		WithDiagnosticEngine(),
		WithCallObserver(func(st CallStats) {
			obsCh <- st
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	waitObs := func() CallStats {
		t.Helper()
		select {
		case st := <-obsCh:
			return st
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for CallStats observation")
			return CallStats{}
		}
	}

	ctx := context.Background()
	// Warm up one call to learn the current monotonic ticket counter.
	if _, err := h.Call(ctx, []byte{0, 1}); err != nil {
		t.Fatalf("warm-up Call: %v", err)
	}
	warmObs := waitObs()
	nextTicket := warmObs.Ticket + 1

	s := h.state
	in := make([]byte, 64<<10)
	in[0] = 0 // diagnostic echo

	// Perform the exact callSpill allocation + copy timing before submitPrepared.
	if !s.enterCgo() {
		t.Fatal("enterCgo failed on open handle")
	}
	callStart := time.Now()
	bufID, slice, err := bufAllocFn(s.ptr, len(in))
	if err != nil {
		s.cgoMu.RUnlock()
		t.Fatalf("bufAllocFn: %v", err)
	}
	copy(slice, in)
	s.cgoMu.RUnlock()
	spillDur := time.Since(callStart)
	if spillDur <= 0 {
		t.Fatalf("expected spillDur > 0, got %v", spillDur)
	}

	// Simulate the fast-worker race: deliver runs for nextTicket while its
	// permit is in s.sem, before submitPrepared inserts into semTickets or
	// callTimings.
	s.sem <- struct{}{}
	s.deliver(nextTicket, callResult{data: []byte{0}}, 0, slotTelemetry{available: true}, false)
	<-s.sem

	s.mu.Lock()
	pending, ok := s.pendingObserve[nextTicket]
	s.mu.Unlock()
	if !ok {
		t.Fatalf("expected pendingObserve entry for ticket %d", nextTicket)
	}
	if pending.stats.InFlight != 0 {
		t.Fatalf("pendingObserve InFlight = %d, want 0", pending.stats.InFlight)
	}

	// Now run submitPrepared with the spill timing; it matches pendingObserve
	// and invokes the observer with SpillDuration and TotalDuration populated.
	gotTicket, _, _, _, _, err := s.submitPrepared(ctx, nil, bufID, nil, &callTiming{start: callStart, spillDur: spillDur}, false)
	if err != nil {
		t.Fatalf("submitPrepared: %v", err)
	}
	if gotTicket != nextTicket {
		t.Fatalf("submitPrepared ticket = %d, want %d", gotTicket, nextTicket)
	}

	st := waitObs()
	if st.Ticket != nextTicket {
		t.Fatalf("observed ticket = %d, want %d", st.Ticket, nextTicket)
	}
	if st.InFlight != 0 {
		t.Fatalf("pendingObserve delivered InFlight = %d, want 0", st.InFlight)
	}
	if st.SpillDuration != spillDur {
		t.Fatalf("pendingObserve SpillDuration = %v, want %v", st.SpillDuration, spillDur)
	}
	if st.TotalDuration < st.SpillDuration {
		t.Fatalf("pendingObserve TotalDuration (%v) < SpillDuration (%v)", st.TotalDuration, st.SpillDuration)
	}
}

// checkCollectAccounting fails unless pendingCollect is exactly the number of
// delivered tickets whose waiter has not collected.
func checkCollectAccounting(t *testing.T, s *handleState, when string) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	delivered := 0
	for _, ch := range s.pending {
		if ch == nil {
			delivered++
		}
	}
	if s.pendingCollect != delivered {
		t.Errorf("%s: pendingCollect = %d, want %d (delivered, uncollected tickets)", when, s.pendingCollect, delivered)
	}
}

// waitTelemetryIdle fails unless the handle settles with no permit held and
// every map and count the observer keeps back at zero.
func waitTelemetryIdle(t *testing.T, s *handleState, when string) {
	t.Helper()
	var got string
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		checkCollectAccounting(t, s, when)
		s.mu.Lock()
		sem, pc := len(s.sem), s.pendingCollect
		timings, observe, pending := len(s.callTimings), len(s.pendingObserve), len(s.pending)
		s.mu.Unlock()
		if sem == 0 && pc == 0 && timings == 0 && observe == 0 && pending == 0 {
			return
		}
		got = fmt.Sprintf("permits=%d pendingCollect=%d callTimings=%d pendingObserve=%d pending=%d",
			sem, pc, timings, observe, pending)
	}
	t.Fatalf("%s: handle never settled: %s", when, got)
}

// Every way a ticket can end returns the InFlight accounting to zero: fused
// calls, Submit with each collector, calls and tickets abandoned at a
// deadline, Discard before and after completion, then poison and Close.
func TestTelemetry_InFlightReturnsToZeroOnEveryPath(t *testing.T) {
	open := func(t *testing.T, opts ...Option) (*Handle, chan CallStats) {
		t.Helper()
		obsCh := make(chan CallStats, 4096)
		h, err := Open(append([]Option{
			WithPoolSize(4),
			WithDiagnosticEngine(),
			WithCallObserver(func(st CallStats) {
				if st.InFlight < 0 || st.InFlight > 3 {
					t.Errorf("InFlight = %d with a pool of 4, want 0 to 3", st.InFlight)
				}
				obsCh <- st
			}),
		}, opts...)...)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = h.Close() })
		return h, obsCh
	}
	// expectZero makes one serial call on an idle handle and reads its gauge.
	// Reports of earlier calls can still be arriving, so it goes by ticket.
	expectZero := func(t *testing.T, h *Handle, obsCh chan CallStats, when string) {
		t.Helper()
		waitTelemetryIdle(t, h.state, when)
		tk, err := h.Submit(context.Background(), []byte{0, 1})
		if err != nil {
			t.Fatalf("%s: probe Submit: %v", when, err)
		}
		if _, err := h.Wait(context.Background(), tk); err != nil {
			t.Fatalf("%s: probe Wait: %v", when, err)
		}
		timeout := time.After(10 * time.Second)
		for {
			select {
			case st := <-obsCh:
				if st.Ticket != tk {
					continue
				}
				if st.InFlight != 0 {
					t.Fatalf("%s: InFlight = %d on an idle handle, want 0", when, st.InFlight)
				}
			case <-timeout:
				t.Fatalf("%s: no report for the probe call", when)
			}
			break
		}
		waitTelemetryIdle(t, h.state, when+" (after probe)")
	}
	bg := context.Background()
	spill := make([]byte, MaxInlineBytes+1)
	slow := []byte{5, 5} // about 50 ms, stops early when cancelled

	paths := []struct {
		name string
		run  func(h *Handle) error
	}{
		{"Call", func(h *Handle) error { _, err := h.Call(bg, []byte{0, 1}); return err }},
		{"Call spilled", func(h *Handle) error { _, err := h.Call(bg, spill); return err }},
		{"CallBuffer", func(h *Handle) error {
			in, err := h.NewBuffer(MaxInlineBytes + 1)
			if err != nil {
				return err
			}
			defer in.Free()
			in.Bytes()[0] = 0
			out, err := h.CallBuffer(bg, in)
			if err == nil {
				out.Free()
			}
			return err
		}},
		{"Call engine error", func(h *Handle) error {
			if _, err := h.Call(ContextWithOpcode(bg, 99999), []byte{0}); err == nil {
				return errors.New("unregistered opcode succeeded")
			}
			return nil
		}},
		{"Submit then Wait", func(h *Handle) error {
			tk, err := h.Submit(bg, []byte{0, 1})
			if err != nil {
				return err
			}
			_, err = h.Wait(bg, tk)
			return err
		}},
		{"Submit then WaitBuffer", func(h *Handle) error {
			tk, err := h.Submit(bg, []byte{0, 1})
			if err != nil {
				return err
			}
			out, err := h.WaitBuffer(bg, tk)
			if err == nil {
				out.Free()
			}
			return err
		}},
		{"Wait on a running job", func(h *Handle) error {
			tk, err := h.Submit(bg, []byte{5, 1})
			if err != nil {
				return err
			}
			_, err = h.Wait(bg, tk)
			return err
		}},
		{"Call abandoned at its deadline", func(h *Handle) error {
			ctx, cancel := context.WithTimeout(bg, 2*time.Millisecond)
			defer cancel()
			if _, err := h.Call(ctx, slow); !errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("got %v, want DeadlineExceeded", err)
			}
			return nil
		}},
		{"Wait with an ended context", func(h *Handle) error {
			tk, err := h.Submit(bg, slow)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithCancel(bg)
			cancel()
			if _, err := h.Wait(ctx, tk); err != nil && !errors.Is(err, context.Canceled) {
				return err
			}
			return nil
		}},
		{"Discard while running", func(h *Handle) error {
			tk, err := h.Submit(bg, []byte{5, 1})
			if err != nil {
				return err
			}
			return h.Discard(tk)
		}},
		{"Discard after completion", func(h *Handle) error {
			tk, err := h.Submit(bg, []byte{0, 1})
			if err != nil {
				return err
			}
			for {
				h.state.mu.Lock()
				_, done := h.state.completed[tk]
				h.state.mu.Unlock()
				if done {
					return h.Discard(tk)
				}
				time.Sleep(50 * time.Microsecond)
			}
		}},
	}

	for _, p := range paths {
		t.Run(p.name, func(t *testing.T) {
			h, obsCh := open(t)
			for range 3 {
				if err := p.run(h); err != nil {
					t.Fatal(err)
				}
				expectZero(t, h, obsCh, p.name)
			}
		})
	}

	// All of them at once, where a fast worker also beats its submitter to mu.
	t.Run("mixed load", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			opts []Option
		}{{"ring", nil}, {"pipe", []Option{withPipeOnly()}}} {
			t.Run(tc.name, func(t *testing.T) {
				h, obsCh := open(t, tc.opts...)
				var wg sync.WaitGroup
				for g := range 8 {
					wg.Go(func() {
						for i := range 5 * len(paths) {
							p := paths[(g+i)%len(paths)]
							if err := p.run(h); err != nil {
								t.Errorf("%s: %v", p.name, err)
							}
							checkCollectAccounting(t, h.state, p.name)
						}
					})
				}
				wg.Wait()
				expectZero(t, h, obsCh, "mixed load")
			})
		}
	})

	for _, end := range []struct {
		name string
		run  func(h *Handle)
	}{
		{"poison", func(h *Handle) {
			if _, err := h.Call(bg, []byte{1}); !errors.Is(err, ErrPanic) {
				t.Errorf("panic Call: %v, want ErrPanic", err)
			}
		}},
		{"close", func(h *Handle) { _ = h.Close() }},
	} {
		t.Run(end.name, func(t *testing.T) {
			h, _ := open(t)
			var wg sync.WaitGroup
			for range 3 {
				wg.Go(func() { _, _ = h.Call(bg, slow) })
			}
			for deadline := time.Now().Add(10 * time.Second); len(h.state.sem) < 3 && time.Now().Before(deadline); {
				time.Sleep(100 * time.Microsecond)
			}
			end.run(h)
			wg.Wait()
			waitTelemetryIdle(t, h.state, end.name)
		})
	}
}

// A job can finish before its submitter registers the ticket. Until the
// submitter returns that permit, other calls must not report it as in flight.
func TestTelemetry_InFlightSkipsFinishedUnregisteredCall(t *testing.T) {
	obsCh := make(chan CallStats, 4)
	h, err := Open(WithPoolSize(3), WithDiagnosticEngine(), WithCallObserver(func(st CallStats) { obsCh <- st }))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()
	s := h.state

	const fast, waited uint64 = 1_000_001, 1_000_002
	s.sem <- struct{}{}
	s.sem <- struct{}{}
	s.mu.Lock()
	s.semTickets[waited] = struct{}{}
	s.pending[waited] = make(chan callResult, 1)
	s.callTimings[waited] = callTiming{start: time.Now()}
	s.mu.Unlock()

	s.deliver(fast, callResult{}, 0, slotTelemetry{}, false)
	s.deliver(waited, callResult{}, 0, slotTelemetry{}, false)
	if st := <-obsCh; st.Ticket != waited || st.InFlight != 0 {
		t.Errorf("ticket %d InFlight = %d, want ticket %d with 0: both calls have finished", st.Ticket, st.InFlight, waited)
	}

	s.mu.Lock()
	s.collectLocked(waited)
	delete(s.pendingObserve, fast)
	delete(s.completed, fast)
	s.uncollectedCount.Store(0)
	<-s.sem
	s.mu.Unlock()
	waitTelemetryIdle(t, s, "after both are collected")
}

// The completion reader stopping hands every waiter an error. Those waiters,
// and any already holding a result, still collect one by one.
func TestTelemetry_ReaderExitKeepsUncollectedCount(t *testing.T) {
	h, err := Open(WithPoolSize(2), WithDiagnosticEngine(), WithCallObserver(func(CallStats) {}))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()
	s := h.state

	const done, running uint64 = 1_000_001, 1_000_002
	s.sem <- struct{}{}
	s.sem <- struct{}{}
	s.mu.Lock()
	for _, tk := range []uint64{done, running} {
		s.semTickets[tk] = struct{}{}
		s.pending[tk] = make(chan callResult, 1)
		s.callTimings[tk] = callTiming{start: time.Now()}
	}
	s.mu.Unlock()
	s.deliver(done, callResult{}, 0, slotTelemetry{}, false)

	if err := s.pipe.SetReadDeadline(time.Now()); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	<-s.drainDone
	checkCollectAccounting(t, s, "after the reader exits")
	for _, tk := range []uint64{done, running} {
		s.mu.Lock()
		s.collectLocked(tk)
		s.mu.Unlock()
		checkCollectAccounting(t, s, "after a collect")
	}
	waitTelemetryIdle(t, s, "after both collect")
}

func TestTelemetry_ResultBufBytesTracksLiveRustResultBuffersSeparatelyFromBufBytes(t *testing.T) {
	obsCh := make(chan CallStats, 16)
	h, err := Open(
		WithPoolSize(2),
		WithDiagnosticEngine(),
		WithBufferBudget(8192),
		WithCallObserver(func(st CallStats) {
			obsCh <- st
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	waitObs := func() CallStats {
		t.Helper()
		select {
		case st := <-obsCh:
			return st
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for CallStats observation")
			return CallStats{}
		}
	}

	ctx := context.Background()
	const resultSize = MaxInlineBytes + 1 // 4097B -> promoted to Rust-owned Buffer

	// Allocate a caller-owned input buffer (charged to BufBytes).
	inBuf, err := h.NewBuffer(resultSize)
	if err != nil {
		t.Fatalf("NewBuffer(%d): %v", resultSize, err)
	}
	defer inBuf.Free()
	inData := echoInput(resultSize)
	copy(inBuf.Bytes(), inData)

	// Submit and collect a >4096B WaitBuffer result.
	tk, err := h.Submit(ctx, inBuf)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	_ = waitObs() // observation for the large job itself (before WaitBuffer wraps it)

	resBuf, err := h.WaitBuffer(ctx, tk)
	if err != nil {
		t.Fatalf("WaitBuffer: %v", err)
	}
	if resBuf.ID() == 0 {
		t.Fatalf("expected Rust-backed result buffer (ID > 0) for %dB result", resultSize)
	}

	// Trigger a probe call while holding resBuf: ResultBufBytes must reflect
	// resultSize while BufBytes remains unchanged (only inBuf).
	if _, err := h.Call(ctx, []byte{0, 1}); err != nil {
		t.Fatalf("probe Call while holding resBuf: %v", err)
	}
	stHeld := waitObs()
	if stHeld.ResultBufBytes != resultSize {
		t.Fatalf("ResultBufBytes while holding WaitBuffer = %d, want %d", stHeld.ResultBufBytes, resultSize)
	}
	if stHeld.BufBytes != resultSize {
		t.Fatalf("BufBytes while holding WaitBuffer = %d, want %d (caller input buffer only)", stHeld.BufBytes, resultSize)
	}

	// Free resBuf and verify ResultBufBytes returns to 0 while BufBytes stays intact.
	if err := resBuf.Free(); err != nil {
		t.Fatalf("resBuf.Free: %v", err)
	}
	if _, err := h.Call(ctx, []byte{0, 2}); err != nil {
		t.Fatalf("probe Call after Free: %v", err)
	}
	stFreed := waitObs()
	if stFreed.ResultBufBytes != 0 {
		t.Fatalf("ResultBufBytes after Free = %d, want 0", stFreed.ResultBufBytes)
	}
	if stFreed.BufBytes != resultSize {
		t.Fatalf("BufBytes after resBuf.Free = %d, want %d", stFreed.BufBytes, resultSize)
	}
}

func TestTelemetry_ResultBufBytesReturnsWhenABufferIsForgotten(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	ctx := context.Background()
	in, err := h.NewBuffer(MaxInlineBytes + 1)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Free()
	copy(in.Bytes(), echoInput(MaxInlineBytes+1))

	func() {
		out, err := h.CallBuffer(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		if got := h.state.resultBufBytes.Load(); got != MaxInlineBytes+1 {
			t.Fatalf("gauge holds %d bytes, want %d", got, MaxInlineBytes+1)
		}
		runtime.KeepAlive(out)
	}()
	eventually(t, "the forgotten result to leave the gauge", func() bool {
		runtime.GC()
		return h.state.resultBufBytes.Load() == 0
	})
}
