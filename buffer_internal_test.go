package gusset

import (
	"context"
	"errors"
	"math"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestReserveBudget_GuardsAndOverflow(t *testing.T) {
	t.Run("negative request is rejected even without budget", func(t *testing.T) {
		s := &handleState{bufBudget: 0}
		if s.reserveBudget(-1) {
			t.Fatal("reserveBudget(-1) succeeded with unlimited budget")
		}
		s.bufBudget = 1024
		if s.reserveBudget(-1) {
			t.Fatal("reserveBudget(-1) succeeded with positive budget")
		}
		if s.reserveBudget(math.MinInt64) {
			t.Fatal("reserveBudget(math.MinInt64) succeeded")
		}
		if got := s.bufBytes.Load(); got != 0 {
			t.Fatalf("bufBytes mutated to %d after rejected negative reservations", got)
		}
	})

	t.Run("zero request succeeds without changing bufBytes", func(t *testing.T) {
		s := &handleState{bufBudget: 100}
		s.bufBytes.Store(100)
		if !s.reserveBudget(0) {
			t.Fatal("reserveBudget(0) failed at full budget")
		}
		if got := s.bufBytes.Load(); got != 100 {
			t.Fatalf("bufBytes changed from 100 to %d", got)
		}
	})

	t.Run("signed int64 addition overflow is rejected", func(t *testing.T) {
		s := &handleState{bufBudget: math.MaxInt64}
		s.bufBytes.Store(1024)
		if s.reserveBudget(math.MaxInt64) {
			t.Fatal("reserveBudget(math.MaxInt64) wrapped around and succeeded")
		}
		if got := s.bufBytes.Load(); got != 1024 {
			t.Fatalf("bufBytes corrupted to %d after overflow attempt", got)
		}

		s.bufBytes.Store(math.MaxInt64 - 10)
		if s.reserveBudget(11) {
			t.Fatal("reserveBudget(11) overflowed math.MaxInt64 and succeeded")
		}
		if !s.reserveBudget(10) {
			t.Fatal("reserveBudget(10) should fit exact remaining budget")
		}
		if got := s.bufBytes.Load(); got != math.MaxInt64 {
			t.Fatalf("bufBytes = %d, want math.MaxInt64", got)
		}
	})

	t.Run("corrupted negative or over-budget current accounting fails closed", func(t *testing.T) {
		s := &handleState{bufBudget: 100}
		s.bufBytes.Store(-1)
		if s.reserveBudget(1) {
			t.Fatal("reserveBudget succeeded when cur < 0")
		}
		s.bufBytes.Store(101)
		if s.reserveBudget(1) {
			t.Fatal("reserveBudget succeeded when cur > bufBudget")
		}
	})

	t.Run("valid in-budget reservations succeed", func(t *testing.T) {
		s := &handleState{bufBudget: 100}
		if !s.reserveBudget(60) {
			t.Fatal("reserveBudget(60) failed")
		}
		if !s.reserveBudget(40) {
			t.Fatal("reserveBudget(40) failed")
		}
		if s.reserveBudget(1) {
			t.Fatal("reserveBudget(1) exceeded budget")
		}
		if got := s.bufBytes.Load(); got != 100 {
			t.Fatalf("bufBytes = %d, want 100", got)
		}
	})
}

func TestClampUint64ToInt64(t *testing.T) {
	cases := []struct {
		in   uint64
		want int64
	}{
		{0, 0},
		{1, 1},
		{42, 42},
		{uint64(math.MaxInt64), math.MaxInt64},
		{uint64(math.MaxInt64) + 1, math.MaxInt64},
		{math.MaxUint64, math.MaxInt64},
	}
	for _, tc := range cases {
		if got := clampUint64ToInt64(tc.in); got != tc.want {
			t.Errorf("clampUint64ToInt64(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// A Submit the engine refuses leaves the buffer writable. Submit marks the
// buffer as submitted before Rust answers, and that mark must not stop Write.
func TestBufferWriteAfterRejectedSubmit(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	buf, err := h.NewBuffer(8192)
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Free()

	// An id Rust never issued is refused inside ffi.Submit.
	id := buf.id
	buf.id = 1 << 40
	_, err = h.Submit(context.Background(), buf)
	buf.id = id
	if err == nil {
		t.Fatal("Submit with an unknown buffer id succeeded, want a refusal")
	}
	if buf.access.Load()&bufferSubmitted == 0 {
		t.Fatalf("Submit failed (%v) before reaching the engine", err)
	}

	if err := buf.Write(func(dst []byte) error { dst[0] = 0; return nil }); err != nil {
		t.Fatalf("Write after a rejected Submit = %v, want nil", err)
	}
	buf.Seal()
	if err := buf.Write(func([]byte) error { return nil }); !errors.Is(err, ErrBufferSealed) {
		t.Fatalf("Write after Seal = %v, want ErrBufferSealed", err)
	}
}

// Every small result allocates a Buffer, so one more size class shows up in the
// B/op of CallBuffer and WaitBuffer.
func TestBufferStaysInThe96ByteSizeClass(t *testing.T) {
	if size := reflect.TypeFor[Buffer]().Size(); size > 96 {
		t.Fatalf("Buffer is %d bytes, want at most 96", size)
	}
}

// waitFor polls cond, which must become true without further help.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
	}
}

// A Write that is about to be refused has claimed the buffer but runs no
// callback, so a Submit that meets the claim must be admitted. Holding s.mu
// stops the Write between its claim and its in-flight check.
func TestSubmitIsNotRefusedByAWriteThatWillNotRun(t *testing.T) {
	h, err := Open(WithPoolSize(2), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	buf, err := h.NewBuffer(8192)
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Free()
	if err := buf.Write(func(dst []byte) error {
		dst[0], dst[1], dst[2] = 9, 20, 0 // sleep 200 ms, then echo
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	first, err := h.Submit(ctx, buf)
	if err != nil {
		t.Fatal(err)
	}

	s := h.state
	unlock := sync.OnceFunc(s.mu.Unlock)
	s.mu.Lock()
	defer unlock()
	wrote := make(chan error, 1)
	go func() {
		wrote <- buf.Write(func([]byte) error {
			t.Error("Write callback ran while a job was in flight")
			return nil
		})
	}()
	waitFor(t, "Write holds its claim", func() bool { return buf.access.Load()&bufferClaimed != 0 })

	type submitted struct {
		ticket uint64
		err    error
	}
	second := make(chan submitted, 1)
	go func() {
		ticket, err := h.Submit(ctx, buf)
		second <- submitted{ticket, err}
	}()
	// The Submit is through once its window is open; it then waits for s.mu.
	waitFor(t, "Submit takes the claim or is refused", func() bool {
		return buf.access.Load()&bufferSubmitting != 0 || len(second) != 0
	})
	unlock()

	got := <-second
	if got.err != nil {
		t.Fatalf("Submit during a Write that does not run its callback = %v, want nil", got.err)
	}
	if err := <-wrote; !errors.Is(err, ErrBufferInFlight) {
		t.Fatalf("Write = %v, want ErrBufferInFlight", err)
	}
	for _, ticket := range []uint64{first, got.ticket} {
		if _, err := h.Wait(ctx, ticket); err != nil {
			t.Fatal(err)
		}
	}
	if got := buf.access.Load(); got != bufferSubmitted {
		t.Fatalf("access = %#x after every job ended, want only the submitted bit", got)
	}
}

// A callback that panics or calls runtime.Goexit has ended: the buffer can be
// submitted and written afterwards.
func TestBufferCallbackThatDoesNotReturnReleasesTheBuffer(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	for _, lend := range []struct {
		name string
		call func(*Buffer, func([]byte) error) error
	}{{"View", (*Buffer).View}, {"Write", (*Buffer).Write}} {
		for _, exit := range []struct {
			name string
			call func()
		}{{"panic", func() { panic("callback") }}, {"Goexit", runtime.Goexit}} {
			t.Run(lend.name+"/"+exit.name, func(t *testing.T) {
				buf, err := h.NewBuffer(8192)
				if err != nil {
					t.Fatal(err)
				}
				defer buf.Free()
				done := make(chan struct{})
				go func() {
					defer close(done)
					defer func() { _ = recover() }()
					_ = lend.call(buf, func(dst []byte) error {
						dst[0] = 0
						exit.call()
						return nil
					})
				}()
				<-done
				if _, err := h.CallBuffer(context.Background(), buf); err != nil {
					t.Fatalf("CallBuffer afterwards = %v, want nil", err)
				}
				if err := buf.Write(func([]byte) error { return nil }); err != nil {
					t.Fatalf("Write afterwards = %v, want nil", err)
				}
			})
		}
	}
}

// Free, Write and Submit race on one buffer. Each either does its work or is
// refused; a Submit may not find the buffer busy once the Write has ended, and
// a Write may not run once Free has returned.
func TestBufferFreeRacesWriteAndSubmit(t *testing.T) {
	h, err := Open(WithPoolSize(2), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	ctx := context.Background()
	for range 200 {
		buf, err := h.NewBuffer(8192)
		if err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			<-start
			_ = buf.Write(func(dst []byte) error { clear(dst); return nil })
		})
		wg.Go(func() {
			<-start
			if ticket, err := h.Submit(ctx, buf); err == nil {
				if _, err := h.Wait(ctx, ticket); err != nil {
					t.Errorf("Wait = %v, want nil", err)
				}
			}
		})
		wg.Go(func() {
			<-start
			if err := buf.Free(); err != nil {
				t.Errorf("Free = %v, want nil", err)
			}
		})
		close(start)
		wg.Wait()
		if got := buf.access.Load() &^ bufferSubmitted; got != 0 {
			t.Fatalf("access = %#x with nothing running, want no claim, writer or submit window", got)
		}
		if err := buf.Write(func([]byte) error {
			t.Error("Write callback ran on a freed buffer")
			return nil
		}); err == nil {
			t.Fatal("Write on a freed buffer succeeded")
		}
	}
}

// Two submitters wait at the uncollected ceiling and one slot frees. If the one
// that is woken finds its buffer busy, the slot is still free and the wake must
// go on to the other.
func TestBusySubmitPassesOnTheUncollectedSignal(t *testing.T) {
	h, err := Open(WithPoolSize(2), WithMaxUncollected(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	s := h.state
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	buf, err := h.NewBuffer(8192)
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Free()

	first, err := h.Submit(ctx, []byte{0, 1})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the first result is stored", func() bool { return s.uncollectedCount.Load() == 1 })

	busy := make(chan error, 1)
	go func() {
		_, err := h.Submit(ctx, buf)
		busy <- err
	}()
	waitFor(t, "the first submitter waits", func() bool { return s.uncollectedWaiters.Load() == 1 })
	time.Sleep(20 * time.Millisecond) // from the count to the channel receive, so it is woken first
	other := make(chan error, 1)
	go func() {
		_, err := h.Submit(ctx, []byte{0, 2})
		other <- err
	}()
	waitFor(t, "the second submitter waits", func() bool { return s.uncollectedWaiters.Load() == 2 })
	time.Sleep(20 * time.Millisecond)

	if err := buf.Write(func([]byte) error {
		if _, err := h.Wait(ctx, first); err != nil {
			return err
		}
		if err := <-busy; !errors.Is(err, ErrBufferBusy) {
			t.Errorf("Submit during the Write callback = %v, want ErrBufferBusy", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-other; err != nil {
		t.Fatalf("second submitter = %v, want nil: the wake was lost", err)
	}
}
