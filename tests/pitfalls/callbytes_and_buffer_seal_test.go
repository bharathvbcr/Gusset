package pitfalls_test

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/tests/internal/livebytes"
)

// TestPitfall_BufferViewRacesClose proves Buffer.View holds cgoMu.RLock and
// b.mu.Lock across its callback and keeps the Buffer alive, so racing
// Buffer.View against Handle.Close under -race and GOGC=1 never causes a data
// race, use-after-free, or torn read.
func TestPitfall_BufferViewRacesClose(t *testing.T) {
	for iter := range 50 {
		h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("iter %d: Open failed: %v", iter, err)
		}

		const size = 8192
		buf, err := h.NewBuffer(size)
		if err != nil {
			_ = h.Close()
			t.Fatalf("iter %d: NewBuffer failed: %v", iter, err)
		}
		fillByte := byte(0xA5 ^ byte(iter))
		if err := buf.View(func(b []byte) error {
			for i := range b {
				b[i] = fillByte
			}
			return nil
		}); err != nil {
			_ = buf.Free()
			_ = h.Close()
			t.Fatalf("iter %d: initial View failed: %v", iter, err)
		}

		var wg sync.WaitGroup
		var start atomic.Bool
		var viewed atomic.Int64
		var closedErrs atomic.Int64

		const readers = 4
		for range readers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for !start.Load() {
					runtime.Gosched()
				}
				for range 100 {
					err := buf.View(func(b []byte) error {
						if len(b) != size {
							t.Errorf("iter %d: unexpected len %d, want %d", iter, len(b), size)
							return nil
						}
						// Read first, middle, and last cache lines while holding locks.
						if b[0] != fillByte || b[size/2] != fillByte || b[size-1] != fillByte {
							t.Errorf("iter %d: corrupted view bytes: got (%#x, %#x, %#x), want %#x",
								iter, b[0], b[size/2], b[size-1], fillByte)
						}
						return nil
					})
					if err == nil {
						viewed.Add(1)
					} else if errors.Is(err, gusset.ErrClosed) {
						closedErrs.Add(1)
						return
					} else {
						t.Errorf("iter %d: unexpected View error: %v", iter, err)
						return
					}
				}
			}()
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			for !start.Load() {
				runtime.Gosched()
			}
			time.Sleep(time.Duration(iter%3) * 10 * time.Microsecond)
			_ = h.Close()
		}()

		start.Store(true)
		wg.Wait()

		// After Close, View must return ErrClosed.
		if err := buf.View(func(b []byte) error { return nil }); !errors.Is(err, gusset.ErrClosed) {
			t.Fatalf("iter %d: View after Close returned %v, want ErrClosed", iter, err)
		}
		_ = buf.Free()
	}
}

// TestPitfall_CallBytesHandlesLargePayloadsWhileCallStaysInlineOnly proves
// Handle.CallBytes handles <=4096B, 4097B, and 64KiB payloads (charging and
// releasing WithBufferBudget), while Handle.Call and Handle.Submit(ctx, []byte)
// continue to reject raw slices above 4096 bytes with ErrInputTooLarge.
func TestPitfall_CallBytesHandlesLargePayloadsWhileCallStaysInlineOnly(t *testing.T) {
	base := livebytes.Quiesce(t)

	const budget = 128 * 1024
	h, err := gusset.Open(
		gusset.WithPoolSize(4),
		gusset.WithDiagnosticEngine(),
		gusset.WithBufferBudget(budget),
	)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	ctx := context.Background()

	// Helper to build a mode-0 (echo) payload of length n.
	makePayload := func(n int) []byte {
		p := make([]byte, n)
		for i := range p {
			p[i] = byte(i*31 + 7)
		}
		if n > 0 {
			p[0] = 0 // diagnostic mode 0: echo
		}
		return p
	}

	// 1. Handle.Submit must still reject raw []byte above 4096 bytes with ErrInputTooLarge.
	p4097 := makePayload(4097)
	if _, err := h.Submit(ctx, p4097); !errors.Is(err, gusset.ErrInputTooLarge) {
		t.Fatalf("Submit(4097B) = %v, want ErrInputTooLarge", err)
	}

	// 2. Handle.CallBytes succeeds across inline (0, 64, 4096) and spilled (4097, 64KiB) sizes.
	for _, n := range []int{0, 64, 4096, 4097, 64 * 1024} {
		in := makePayload(n)
		got, err := h.CallBytes(ctx, in)
		if err != nil {
			t.Fatalf("CallBytes(%dB) failed: %v", n, err)
		}
		if !bytes.Equal(got, in) {
			t.Fatalf("CallBytes(%dB) response mismatch: len got %d want %d", n, len(got), len(in))
		}
	}

	// 3. CallBytes charges WithBufferBudget for spilled payloads (>4096B) and
	// releases the budget when done.
	overBudget := makePayload(budget + 1)
	if _, err := h.CallBytes(ctx, overBudget); !errors.Is(err, gusset.ErrBufferBudget) {
		t.Fatalf("CallBytes(budget+1) = %v, want ErrBufferBudget", err)
	}

	// Verify budget was not leaked: allocating the full budget still succeeds.
	fullBuf, err := h.NewBuffer(budget)
	if err != nil {
		t.Fatalf("NewBuffer(budget) after CallBytes failed (budget leaked?): %v", err)
	}
	// While fullBuf holds the budget, a spilled CallBytes must fail with ErrBufferBudget,
	// whereas an inline CallBytes (<=4096B) must still succeed without touching the budget.
	if _, err := h.CallBytes(ctx, p4097); !errors.Is(err, gusset.ErrBufferBudget) {
		_ = fullBuf.Free()
		t.Fatalf("CallBytes(4097B) with full budget = %v, want ErrBufferBudget", err)
	}
	if got, err := h.CallBytes(ctx, makePayload(4096)); err != nil || len(got) != 4096 {
		_ = fullBuf.Free()
		t.Fatalf("CallBytes(4096B) with full budget = (%d bytes, %v), want inline success", len(got), err)
	}
	if err := fullBuf.Free(); err != nil {
		t.Fatalf("fullBuf.Free failed: %v", err)
	}

	// 4. Nil receiver / nil context checks.
	var nilHandle *gusset.Handle
	if _, err := nilHandle.CallBytes(ctx, p4097); !errors.Is(err, gusset.ErrNilHandle) {
		t.Fatalf("nil.CallBytes = %v, want ErrNilHandle", err)
	}
	//lint:ignore SA1012 a nil context is the input under test
	if _, err := h.CallBytes(nil, p4097); !errors.Is(err, gusset.ErrNilContext) {
		t.Fatalf("CallBytes(nil ctx) = %v, want ErrNilContext", err)
	}

	// 5. Temporary Rust buffers allocated by CallBytes must be freed (no leak).
	if after, ok := livebytes.Settle(base); !ok {
		t.Fatalf("LiveBytes leaked after CallBytes: baseline=%d, after=%d", base, after)
	}
}

// TestPitfall_BufferSealPreventsMutationAfterSubmission proves that Buffer.Seal
// and automatic sealing on Submit/CallBuffer prevent subsequent Buffer.View
// access (returning ErrBufferSealed), while still allowing read-only reuse of
// the sealed buffer across multiple calls and View access on unsealed output
// buffers.
func TestPitfall_BufferSealPreventsMutationAfterSubmission(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	ctx := context.Background()

	// 1. Explicit Seal() blocks View with ErrBufferSealed.
	b1, err := h.NewBuffer(4097)
	if err != nil {
		t.Fatalf("NewBuffer failed: %v", err)
	}
	defer b1.Free()

	if err := b1.View(func(dst []byte) error {
		dst[0] = 0
		dst[1] = 0x42
		return nil
	}); err != nil {
		t.Fatalf("View before Seal failed: %v", err)
	}

	b1.Seal()
	b1.Seal() // idempotent

	if err := b1.View(func(dst []byte) error {
		dst[1] = 0x99
		return nil
	}); !errors.Is(err, gusset.ErrBufferSealed) {
		t.Fatalf("View after explicit Seal = %v, want ErrBufferSealed", err)
	}

	// A nil *Buffer's Seal must be a no-op and View must return ErrNilBuffer.
	var nilBuf *gusset.Buffer
	nilBuf.Seal()
	if err := nilBuf.View(func([]byte) error { return nil }); !errors.Is(err, gusset.ErrNilBuffer) {
		t.Fatalf("nil.View = %v, want ErrNilBuffer", err)
	}

	// 2. Submitting an unsealed buffer automatically seals it.
	b2, err := h.NewBuffer(8192)
	if err != nil {
		t.Fatalf("NewBuffer(8192) failed: %v", err)
	}
	defer b2.Free()

	want := make([]byte, 8192)
	for i := range want {
		want[i] = byte(i)
	}
	want[0] = 0 // diagnostic mode 0: echo

	if err := b2.View(func(dst []byte) error {
		copy(dst, want)
		return nil
	}); err != nil {
		t.Fatalf("View to fill b2 failed: %v", err)
	}

	// First CallBuffer auto-seals b2.
	out1, err := h.CallBuffer(ctx, b2)
	if err != nil {
		t.Fatalf("first CallBuffer failed: %v", err)
	}
	defer out1.Free()

	if err := b2.View(func(dst []byte) error {
		dst[1] = 0xFF
		return nil
	}); !errors.Is(err, gusset.ErrBufferSealed) {
		t.Fatalf("View on b2 after CallBuffer = %v, want ErrBufferSealed", err)
	}

	// Output buffer out1 is NOT sealed, so View succeeds on it.
	if err := out1.View(func(src []byte) error {
		if !bytes.Equal(src, want) {
			t.Fatalf("out1 content mismatch")
		}
		return nil
	}); err != nil {
		t.Fatalf("View on unsealed output buffer out1 failed: %v", err)
	}

	// 3. A sealed buffer can be reused read-only across repeated CallBuffer and Submit calls.
	out2, err := h.CallBuffer(ctx, b2)
	if err != nil {
		t.Fatalf("second CallBuffer on sealed b2 failed: %v", err)
	}
	defer out2.Free()

	if err := out2.View(func(src []byte) error {
		if !bytes.Equal(src, want) {
			t.Fatalf("out2 content mismatch")
		}
		return nil
	}); err != nil {
		t.Fatalf("View on out2 failed: %v", err)
	}

	ticket, err := h.Submit(ctx, b2)
	if err != nil {
		t.Fatalf("Submit on sealed b2 failed: %v", err)
	}
	got, err := h.Wait(ctx, ticket)
	if err != nil {
		t.Fatalf("Wait on sealed b2 failed: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("Wait response mismatch on sealed b2")
	}

	// 4. Freed buffer returns an error on View.
	b3, err := h.NewBuffer(128)
	if err != nil {
		t.Fatalf("NewBuffer(128) failed: %v", err)
	}
	if err := b3.Free(); err != nil {
		t.Fatalf("b3.Free failed: %v", err)
	}
	if err := b3.View(func([]byte) error { return nil }); err == nil {
		t.Fatalf("View after Free succeeded, want error")
	}
}

// TestPitfall_BufferSealStopsWrite proves an explicit Seal stops Buffer.Write,
// while the sealing Submit does on its own leaves a buffer reusable: submit,
// wait, Write, submit again.
func TestPitfall_BufferSealStopsWrite(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 8192 bytes come back Rust-owned, 64 bytes in Go memory (id 0).
	for _, size := range []int{8192, 64} {
		in, err := h.NewBuffer(size)
		if err != nil {
			t.Fatalf("NewBuffer(%d) failed: %v", size, err)
		}
		defer in.Free()
		buf, err := h.CallBuffer(ctx, in)
		if err != nil {
			t.Fatalf("CallBuffer(%d) failed: %v", size, err)
		}
		defer buf.Free()

		for round := range 3 {
			if err := buf.Write(func(dst []byte) error {
				dst[0], dst[1] = 0, byte(round+1)
				return nil
			}); err != nil {
				t.Fatalf("size %d round %d: Write failed: %v", size, round, err)
			}
			ticket, err := h.Submit(ctx, buf)
			if err != nil {
				t.Fatalf("size %d round %d: Submit failed: %v", size, round, err)
			}
			out, err := h.Wait(ctx, ticket)
			if err != nil {
				t.Fatalf("size %d round %d: Wait failed: %v", size, round, err)
			}
			if len(out) != size || out[1] != byte(round+1) {
				t.Fatalf("size %d round %d: stale or short echo", size, round)
			}
		}

		buf.Seal()
		called := false
		if err := buf.Write(func([]byte) error {
			called = true
			return nil
		}); !errors.Is(err, gusset.ErrBufferSealed) {
			t.Fatalf("size %d: Write after Seal = %v, want ErrBufferSealed", size, err)
		}
		if called {
			t.Fatalf("size %d: Write ran its callback on a sealed buffer", size)
		}
		if err := buf.Read(func(src []byte) error {
			if src[1] != 3 {
				return errors.New("sealed buffer lost its last write")
			}
			return nil
		}); err != nil {
			t.Fatalf("size %d: Read after Seal: %v", size, err)
		}

		// Still an input after Seal, and still sealed after that job ends.
		out, err := h.CallBuffer(ctx, buf)
		if err != nil {
			t.Fatalf("size %d: CallBuffer on a sealed buffer failed: %v", size, err)
		}
		defer out.Free()
		if err := buf.Write(func([]byte) error { return nil }); !errors.Is(err, gusset.ErrBufferSealed) {
			t.Fatalf("size %d: Write after sealed reuse = %v, want ErrBufferSealed", size, err)
		}
	}
}

// TestPitfall_BufferSealRacesWrite proves that once Seal returns no Write
// callback is running and none starts. writes is deliberately unsynchronized:
// under -race, a Seal that does not order itself after a running Write is
// reported there.
func TestPitfall_BufferSealRacesWrite(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	// Seal waits for a Write callback that is already running.
	buf, err := h.NewBuffer(8192)
	if err != nil {
		t.Fatalf("NewBuffer failed: %v", err)
	}
	defer buf.Free()
	inside, release := make(chan struct{}), make(chan struct{})
	wrote := make(chan error, 1)
	go func() {
		wrote <- buf.Write(func([]byte) error {
			close(inside)
			<-release
			return nil
		})
	}()
	<-inside
	sealed := make(chan struct{})
	go func() {
		buf.Seal()
		close(sealed)
	}()
	select {
	case <-sealed:
		t.Error("Seal returned while a Write callback was running")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := <-wrote; err != nil {
		t.Fatalf("Write that began before Seal = %v, want nil", err)
	}
	<-sealed

	for iter := range 200 {
		buf, err := h.NewBuffer(8192)
		if err != nil {
			t.Fatalf("iter %d: NewBuffer failed: %v", iter, err)
		}
		writes := 0
		var wg sync.WaitGroup
		started := make(chan struct{})
		for g := range 2 {
			wg.Go(func() {
				for i := 0; ; i++ {
					err := buf.Write(func(dst []byte) error {
						writes++
						dst[g] = byte(i)
						return nil
					})
					if g == 0 && i == 0 {
						close(started)
					}
					if errors.Is(err, gusset.ErrBufferSealed) {
						return
					}
					if err != nil {
						t.Errorf("iter %d: Write = %v, want nil or ErrBufferSealed", iter, err)
						return
					}
					if i%64 == 63 {
						runtime.Gosched() // with one P, let Seal run
					}
					if i >= 1_000_000 {
						t.Errorf("iter %d: Write never saw the Seal", iter)
						return
					}
				}
			})
		}
		// Seal lands among running Writes, not before the first.
		<-started
		buf.Seal()
		after := writes
		wg.Wait()
		if writes != after {
			t.Fatalf("iter %d: %d Write callbacks ran after Seal returned", iter, writes-after)
		}
		if err := buf.Free(); err != nil {
			t.Fatalf("iter %d: Free failed: %v", iter, err)
		}
	}
}

// newTestBufferOfKind creates either an id==0 Go-backed buffer (64 B, via
// CallBuffer) or an id!=0 Rust-backed buffer (8192 B, via NewBuffer) and
// verifies its ID matches wantZeroID.
func newTestBufferOfKind(t *testing.T, h *gusset.Handle, wantZeroID bool) *gusset.Buffer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !wantZeroID {
		buf, err := h.NewBuffer(8192)
		if err != nil {
			t.Fatalf("NewBuffer(8192) failed: %v", err)
		}
		if buf.ID() == 0 {
			_ = buf.Free()
			t.Fatalf("expected Rust-backed buffer (id != 0), got 0")
		}
		return buf
	}
	seed, err := h.NewBuffer(64)
	if err != nil {
		t.Fatalf("NewBuffer(64) failed: %v", err)
	}
	defer seed.Free()
	if err := seed.Write(func(dst []byte) error {
		dst[0] = 0 // mode 0: echo
		return nil
	}); err != nil {
		t.Fatalf("seed.Write failed: %v", err)
	}
	buf, err := h.CallBuffer(ctx, seed)
	if err != nil {
		t.Fatalf("CallBuffer(64) failed: %v", err)
	}
	if buf.ID() != 0 {
		_ = buf.Free()
		t.Fatalf("expected Go-backed buffer (id == 0), got %d", buf.ID())
	}
	return buf
}

func assertUniformPayload(t *testing.T, label string, payload []byte) {
	t.Helper()
	if len(payload) < 2 {
		t.Errorf("%s: short payload len=%d", label, len(payload))
		return
	}
	if payload[0] != 0 {
		t.Errorf("%s: unexpected mode byte %#x, want 0", label, payload[0])
		return
	}
	want := payload[1]
	for i := 2; i < len(payload); i++ {
		if payload[i] != want {
			t.Errorf("%s: torn payload at index %d: got %#x, want %#x (first=%#x)", label, i, payload[i], want, want)
			return
		}
	}
}

// TestPitfall_BufferWriteRacesSubmitAndCallBuffer proves that racing
// Buffer.Write against Handle.Submit and Handle.CallBuffer produces zero torn
// payloads and zero data races for both Go-backed (id == 0) and Rust-backed
// (id != 0) buffers.
func TestPitfall_BufferWriteRacesSubmitAndCallBuffer(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wantZeroID bool
	}{
		{name: "go_backed_id0", wantZeroID: true},
		{name: "rust_backed_id_nonzero", wantZeroID: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
			if err != nil {
				t.Fatalf("Open failed: %v", err)
			}
			defer h.Close()

			buf := newTestBufferOfKind(t, h, tc.wantZeroID)
			defer buf.Free()

			if err := buf.Write(func(dst []byte) error {
				dst[0] = 0
				for i := 1; i < len(dst); i++ {
					dst[i] = 0x11
				}
				return nil
			}); err != nil {
				t.Fatalf("initial Write failed: %v", err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()

			// refill writes one uniform byte in two halves with a yield between
			// them, so a job admitted during the callback reads a torn payload.
			refill := func(fill byte) error {
				return buf.Write(func(dst []byte) error {
					dst[0] = 0
					half := len(dst) / 2
					for i := 1; i < half; i++ {
						dst[i] = fill
					}
					runtime.Gosched()
					for i := half; i < len(dst); i++ {
						dst[i] = fill
					}
					return nil
				})
			}

			// Each round starts with no job in flight and no callback running,
			// so its first Write must succeed whatever the scheduler does. The
			// writer then races both submitters. Its writes are bounded, so
			// every submitter gets through in the end.
			const rounds = 60
			var writeInFlight, busy atomic.Int64
			for round := range rounds {
				if err := refill(byte(round%250 + 1)); err != nil {
					t.Fatalf("round %d: Write on an idle buffer failed: %v", round, err)
				}

				start := make(chan struct{})
				var wg sync.WaitGroup
				wg.Go(func() {
					<-start
					for n := range 8 {
						err := refill(byte((round+n)%250 + 2))
						if errors.Is(err, gusset.ErrBufferInFlight) {
							writeInFlight.Add(1)
						} else if err != nil {
							t.Errorf("round %d: unexpected Write error: %v", round, err)
							return
						}
						runtime.Gosched()
					}
				})
				wg.Go(func() {
					<-start
					ticket, err := h.Submit(ctx, buf)
					for errors.Is(err, gusset.ErrBufferBusy) {
						busy.Add(1)
						runtime.Gosched()
						ticket, err = h.Submit(ctx, buf)
					}
					if err != nil {
						t.Errorf("round %d: unexpected Submit error: %v", round, err)
						return
					}
					out, err := h.Wait(ctx, ticket)
					if err != nil {
						t.Errorf("round %d: Wait failed: %v", round, err)
						return
					}
					assertUniformPayload(t, "Submit+Wait", out)
				})
				wg.Go(func() {
					<-start
					out, err := h.CallBuffer(ctx, buf)
					for errors.Is(err, gusset.ErrBufferBusy) {
						busy.Add(1)
						runtime.Gosched()
						out, err = h.CallBuffer(ctx, buf)
					}
					if err != nil {
						t.Errorf("round %d: unexpected CallBuffer error: %v", round, err)
						return
					}
					defer out.Free()
					if err := out.Read(func(src []byte) error {
						assertUniformPayload(t, "CallBuffer", src)
						return nil
					}); err != nil {
						t.Errorf("round %d: out.Read failed: %v", round, err)
					}
				})
				close(start)
				wg.Wait()
				if t.Failed() {
					return
				}
			}
			t.Logf("rounds=%d writeInFlight=%d busy=%d", rounds, writeInFlight.Load(), busy.Load())
		})
	}
}

// TestPitfall_BufferRefusedWriteNeverBlocksSubmit submits one buffer from
// several goroutines while Writes on it are refused because a job is in flight.
// No callback runs, so no Submit may see ErrBufferBusy.
// TestSubmitIsNotRefusedByAWriteThatWillNotRun (root package) forces the
// interleaving; this one looks for others.
func TestPitfall_BufferRefusedWriteNeverBlocksSubmit(t *testing.T) {
	const submitters, perSubmitter = 3, 20
	for _, tc := range []struct {
		name       string
		wantZeroID bool
	}{
		{name: "go_backed_id0", wantZeroID: true},
		{name: "rust_backed_id_nonzero", wantZeroID: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := gusset.Open(gusset.WithPoolSize(submitters*perSubmitter+1), gusset.WithDiagnosticEngine())
			if err != nil {
				t.Fatalf("Open failed: %v", err)
			}
			defer h.Close() // cancels every job below
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()

			buf := newTestBufferOfKind(t, h, tc.wantZeroID)
			defer buf.Free()
			if err := buf.Write(func(dst []byte) error {
				dst[0], dst[1] = 5, 255 // run for 2.55 s or until cancelled
				return nil
			}); err != nil {
				t.Fatalf("Write on an idle buffer failed: %v", err)
			}
			if _, err := h.Submit(ctx, buf); err != nil {
				t.Fatalf("Submit failed: %v", err)
			}

			var stop atomic.Bool
			var refused, ran, busy atomic.Int64
			var writers, submits sync.WaitGroup
			for range 2 {
				writers.Go(func() {
					for !stop.Load() {
						err := buf.Write(func([]byte) error {
							ran.Add(1)
							return nil
						})
						if errors.Is(err, gusset.ErrBufferInFlight) {
							refused.Add(1)
						} else if err != nil {
							t.Errorf("unexpected Write error: %v", err)
							return
						}
					}
				})
			}
			for range submitters {
				submits.Go(func() {
					for range perSubmitter {
						_, err := h.Submit(ctx, buf)
						if errors.Is(err, gusset.ErrBufferBusy) {
							busy.Add(1)
						} else if err != nil {
							t.Errorf("concurrent Submit = %v, want nil", err)
							return
						}
						runtime.Gosched()
					}
				})
			}
			submits.Wait()
			stop.Store(true)
			writers.Wait()
			t.Logf("refused writes=%d callbacks=%d busy=%d", refused.Load(), ran.Load(), busy.Load())
			// A callback can run only if this process stalled for longer than
			// the jobs do, and then a busy buffer is a correct answer.
			if busy.Load() != 0 && ran.Load() == 0 {
				t.Errorf("%d Submits got ErrBufferBusy although no callback ran", busy.Load())
			}
		})
	}
}

// TestPitfall_CallBufferInFlightBlocksWrite covers the synchronous path, which
// registers the ticket in the same step as its waiter: Write is refused while
// CallBuffer's job runs, on both kinds of buffer.
func TestPitfall_CallBufferInFlightBlocksWrite(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wantZeroID bool
	}{
		{name: "go_backed_id0", wantZeroID: true},
		{name: "rust_backed_id_nonzero", wantZeroID: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
			if err != nil {
				t.Fatalf("Open failed: %v", err)
			}
			defer h.Close()
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()

			buf := newTestBufferOfKind(t, h, tc.wantZeroID)
			defer buf.Free()
			if err := buf.Write(func(dst []byte) error {
				dst[0], dst[1], dst[2] = 9, 50, 0 // sleep 500 ms, then echo
				return nil
			}); err != nil {
				t.Fatalf("Write failed: %v", err)
			}

			done := make(chan error, 1)
			go func() {
				out, err := h.CallBuffer(ctx, buf)
				for errors.Is(err, gusset.ErrBufferBusy) { // a Write below was running
					runtime.Gosched()
					out, err = h.CallBuffer(ctx, buf)
				}
				_ = out.Free()
				done <- err
			}()
			for refused := false; !refused; {
				select {
				case err := <-done:
					t.Fatalf("CallBuffer returned %v before any Write was refused", err)
				default:
				}
				// Until the job is admitted this Write runs and changes nothing.
				err := buf.Write(func([]byte) error { return nil })
				refused = errors.Is(err, gusset.ErrBufferInFlight)
				if err == nil {
					time.Sleep(time.Millisecond)
				} else if !refused {
					t.Fatalf("Write = %v, want nil or ErrBufferInFlight", err)
				}
			}
			if err := <-done; err != nil {
				t.Fatalf("CallBuffer failed: %v", err)
			}
			if err := buf.Write(func([]byte) error { return nil }); err != nil {
				t.Fatalf("Write after CallBuffer = %v, want nil", err)
			}
		})
	}
}

// TestPitfall_BufferViewRacesSubmitAndCallBuffer proves that racing
// Buffer.View against Handle.Submit and Handle.CallBuffer produces zero torn
// payloads and zero data races for both Go-backed (id == 0) and Rust-backed
// (id != 0) buffers.
func TestPitfall_BufferViewRacesSubmitAndCallBuffer(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wantZeroID bool
	}{
		{name: "go_backed_id0", wantZeroID: true},
		{name: "rust_backed_id_nonzero", wantZeroID: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
			if err != nil {
				t.Fatalf("Open failed: %v", err)
			}
			defer h.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			for iter := range 60 {
				buf := newTestBufferOfKind(t, h, tc.wantZeroID)
				if err := buf.View(func(dst []byte) error {
					dst[0] = 0
					for i := 1; i < len(dst); i++ {
						dst[i] = 0x22
					}
					return nil
				}); err != nil {
					_ = buf.Free()
					t.Fatalf("iter %d: initial View failed: %v", iter, err)
				}

				var start atomic.Bool
				var wg sync.WaitGroup

				wg.Go(func() {
					for !start.Load() {
						runtime.Gosched()
					}
					fill := byte(iter%250 + 3)
					err := buf.View(func(dst []byte) error {
						dst[0] = 0
						half := len(dst) / 2
						for i := 1; i < half; i++ {
							dst[i] = fill
						}
						runtime.Gosched()
						for i := half; i < len(dst); i++ {
							dst[i] = fill
						}
						return nil
					})
					if err != nil && !errors.Is(err, gusset.ErrBufferSealed) {
						t.Errorf("iter %d: unexpected View error: %v", iter, err)
					}
				})

				wg.Go(func() {
					for !start.Load() {
						runtime.Gosched()
					}
					if iter%2 == 0 {
						ticket, err := h.Submit(ctx, buf)
						if err != nil {
							if !errors.Is(err, gusset.ErrBufferBusy) {
								t.Errorf("iter %d: unexpected Submit error: %v", iter, err)
							}
							return
						}
						out, err := h.Wait(ctx, ticket)
						if err != nil {
							t.Errorf("iter %d: Wait failed: %v", iter, err)
							return
						}
						assertUniformPayload(t, "View-vs-Submit", out)
					} else {
						outBuf, err := h.CallBuffer(ctx, buf)
						if err != nil {
							if !errors.Is(err, gusset.ErrBufferBusy) {
								t.Errorf("iter %d: unexpected CallBuffer error: %v", iter, err)
							}
							return
						}
						if err := outBuf.Read(func(src []byte) error {
							assertUniformPayload(t, "View-vs-CallBuffer", src)
							return nil
						}); err != nil {
							t.Errorf("iter %d: outBuf.Read failed: %v", iter, err)
						}
						_ = outBuf.Free()
					}
				})

				start.Store(true)
				wg.Wait()
				_ = buf.Free()
			}
		})
	}
}

// TestPitfall_HeapBufferInFlightBlocksWrite verifies that a Go-backed (id == 0)
// buffer tracks in-flight jobs via handle-local synthetic keys so Buffer.Write
// returns ErrBufferInFlight during a 200 ms diagnostic sleep job, Buffer.Read
// remains allowed, and Buffer.Write succeeds again after Wait completes.
func TestPitfall_HeapBufferInFlightBlocksWrite(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	buf := newTestBufferOfKind(t, h, true)
	defer buf.Free()

	// Mode 9 sleeps 200ms (20 * 10ms) without checking cancellation, then echoes the suffix.
	if err := buf.Write(func(dst []byte) error {
		dst[0] = 9
		dst[1] = 20 // 200ms
		dst[2] = 0  // mode 0 echo
		dst[3] = 0x5A
		return nil
	}); err != nil {
		t.Fatalf("initial Write failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ticket, err := h.Submit(ctx, buf)
	if err != nil {
		t.Fatalf("Submit(id==0) failed: %v", err)
	}

	// While in flight: Write must return ErrBufferInFlight without invoking fn.
	writeCalled := atomic.Bool{}
	if err := buf.Write(func([]byte) error {
		writeCalled.Store(true)
		return nil
	}); !errors.Is(err, gusset.ErrBufferInFlight) {
		t.Fatalf("Write on in-flight id==0 buffer = %v, want ErrBufferInFlight", err)
	}
	if writeCalled.Load() {
		t.Fatal("Write callback was invoked while id==0 buffer was in flight")
	}

	// While in flight: Read must still be allowed.
	var magic byte
	if err := buf.Read(func(src []byte) error {
		magic = src[3]
		return nil
	}); err != nil {
		t.Fatalf("Read on in-flight id==0 buffer failed: %v", err)
	}
	if magic != 0x5A {
		t.Fatalf("Read on in-flight id==0 buffer got %#x, want 0x5A", magic)
	}

	if _, err := h.Wait(ctx, ticket); err != nil {
		t.Fatalf("Wait failed: %v", err)
	}

	// After completion: Write must succeed immediately.
	if err := buf.Write(func(dst []byte) error {
		dst[0] = 0
		dst[3] = 0xA5
		return nil
	}); err != nil {
		t.Fatalf("Write after Wait on id==0 buffer failed: %v", err)
	}
}

// TestPitfall_ReentrantSubmitInsideBufferCallbackReturnsBusy proves that
// calling Handle.Submit or Handle.CallBuffer on a buffer from inside its own
// Buffer.Write or Buffer.View callback fails fast with ErrBufferBusy without
// blocking or deadlocking.
func TestPitfall_ReentrantSubmitInsideBufferCallbackReturnsBusy(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wantZeroID bool
	}{
		{name: "go_backed_id0", wantZeroID: true},
		{name: "rust_backed_id_nonzero", wantZeroID: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
			if err != nil {
				t.Fatalf("Open failed: %v", err)
			}
			defer h.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			// 1. Inside Buffer.View: Submit and CallBuffer return ErrBufferBusy
			//    and do not seal the buffer.
			bufView := newTestBufferOfKind(t, h, tc.wantZeroID)
			defer bufView.Free()
			if err := bufView.View(func(dst []byte) error {
				dst[0] = 0
				if _, err := h.Submit(ctx, bufView); !errors.Is(err, gusset.ErrBufferBusy) {
					t.Errorf("re-entrant Submit inside View = %v, want ErrBufferBusy", err)
				}
				if _, err := h.CallBuffer(ctx, bufView); !errors.Is(err, gusset.ErrBufferBusy) {
					t.Errorf("re-entrant CallBuffer inside View = %v, want ErrBufferBusy", err)
				}
				return nil
			}); err != nil {
				t.Fatalf("View failed: %v", err)
			}
			// Rejected Submit/CallBuffer must not have sealed bufView.
			if err := bufView.View(func(dst []byte) error {
				dst[1] = 0x77
				return nil
			}); err != nil {
				t.Fatalf("View after rejected re-entrant Submit failed: %v", err)
			}

			// 2. Inside Buffer.Write: Submit and CallBuffer return ErrBufferBusy.
			bufWrite := newTestBufferOfKind(t, h, tc.wantZeroID)
			defer bufWrite.Free()
			if err := bufWrite.Write(func(dst []byte) error {
				dst[0] = 0
				if _, err := h.Submit(ctx, bufWrite); !errors.Is(err, gusset.ErrBufferBusy) {
					t.Errorf("re-entrant Submit inside Write = %v, want ErrBufferBusy", err)
				}
				if _, err := h.CallBuffer(ctx, bufWrite); !errors.Is(err, gusset.ErrBufferBusy) {
					t.Errorf("re-entrant CallBuffer inside Write = %v, want ErrBufferBusy", err)
				}
				return nil
			}); err != nil {
				t.Fatalf("Write failed: %v", err)
			}

			// After Write returns, normal Submit + Wait succeeds.
			ticket, err := h.Submit(ctx, bufWrite)
			if err != nil {
				t.Fatalf("Submit after Write failed: %v", err)
			}
			if _, err := h.Wait(ctx, ticket); err != nil {
				t.Fatalf("Wait after Write failed: %v", err)
			}
		})
	}
}
