package gusset

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"time"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

// Call executes a unit of work synchronously within the caller's context deadline.
//
// Inputs up to 4 KiB travel inline; larger inputs (up to [MaxBufferBytes])
// automatically spill through a temporary Rust-owned buffer copied on the Go
// goroutine (R16), respecting [WithBufferBudget] and [ErrPoisoned], and freed
// before Call returns.
//
// Invariant: callers park on the Go semaphore, never blocking on an OS thread (I4).
func (h *Handle) Call(ctx context.Context, in []byte) ([]byte, error) {
	if h == nil || h.state == nil {
		return nil, ErrNilHandle
	}
	if ctx == nil {
		return nil, ErrNilContext
	}
	res, err := h.state.call(ctx, in)
	runtime.KeepAlive(h)
	return res, err
}

func (s *handleState) call(ctx context.Context, in []byte) ([]byte, error) {
	if len(in) <= MaxInlineBytes {
		if s.closed.Load() || s.drainExited.Load() {
			return nil, s.closedErr()
		}
		if s.poisoned.Load() {
			return nil, errHandlePoisoned
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, takeID, err := s.submitPreparedAndWait(ctx, in, 0, nil, nil)
		return s.finishWait(ctx, res, takeID, err)
	}
	return s.callSpill(ctx, in)
}

// callSpill handles synchronous Call inputs above MaxInlineBytes (4 KiB) up
// to MaxBufferBytes by allocating a temporary Rust buffer via ffi.BufAlloc,
// copying in on the Go goroutine under cgoMu.RLock (R16), submitting by buffer
// ID, waiting for the result, and freeing the temporary buffer without creating
// a *Buffer wrapper or runtime.AddCleanup registration.
func (s *handleState) callSpill(ctx context.Context, in []byte) ([]byte, error) {
	n := len(in)
	if n > MaxBufferBytes {
		return nil, &Error{Code: ErrBadArg.Code, Msg: fmt.Sprintf("buffer size exceeds maximum %d bytes", MaxBufferBytes)}
	}
	if s.closed.Load() || s.drainExited.Load() {
		return nil, s.closedErr()
	}
	if s.poisoned.Load() {
		return nil, errHandlePoisoned
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var charge int64
	if s.bufBudget > 0 {
		if !s.reserveBudget(int64(n)) {
			return nil, ErrBufferBudget
		}
		charge = int64(n)
	}
	if !s.enterCgo() {
		s.releaseBudget(charge)
		return nil, ErrClosed
	}
	if s.poisoned.Load() {
		s.cgoMu.RUnlock()
		s.releaseBudget(charge)
		return nil, errHandlePoisoned
	}
	var spill callTiming
	if s.observer != nil {
		spill.start = time.Now()
	}
	bufID, slice, err := bufAllocFn(s.ptr, n)
	if err != nil {
		s.cgoMu.RUnlock()
		s.releaseBudget(charge)
		if errors.Is(err, ErrPanic) || errors.Is(err, ErrPoisoned) {
			s.latchPoisoned()
		}
		return nil, err
	}
	copy(slice, in)
	s.cgoMu.RUnlock()
	if s.observer != nil {
		spill.spillDur = time.Since(spill.start)
	}

	res, takeID, err := s.submitPreparedAndWait(ctx, nil, bufID, nil, &spill)
	out, waitErr := s.finishWait(ctx, res, takeID, err)
	_ = s.bufFree(bufID)
	s.releaseBudget(charge)
	return out, waitErr
}

// CallBytes executes a unit of work synchronously for a byte slice of any
// supported size (up to [MaxBufferBytes]).
//
// Inputs up to 4 KiB travel inline without allocating a Rust buffer. Larger
// inputs allocate a temporary Rust-owned buffer (charging [WithBufferBudget]),
// copy in under the handle's cgo read lock, submit by buffer ID, wait for
// completion, and free the temporary buffer before returning.
func (h *Handle) CallBytes(ctx context.Context, in []byte) ([]byte, error) {
	if h == nil || h.state == nil {
		return nil, ErrNilHandle
	}
	if ctx == nil {
		return nil, ErrNilContext
	}
	res, err := h.state.call(ctx, in)
	runtime.KeepAlive(h)
	return res, err
}

// CallBuffer is Call for a Rust-owned input buffer, returning an output buffer:
// the whole zero-copy round trip in one call. The output is Rust-owned when it
// is over 4 KiB or is the engine's own buffer, and 64-byte aligned Go memory
// otherwise, as for WaitBuffer.
//
// Call cannot express this. Its input is a []byte, and a []byte over 4 KiB is
// copied into a temporary Rust buffer on every call, which is the copy
// zero-copy exists to avoid. Without this, every adopter following the zero-copy path hand-rolls Submit plus
// WaitBuffer, including the KeepAlive that stops the input Buffer's AddCleanup
// backstop from freeing Rust memory while Rust is still resolving its id.
//
// Like Submit, it returns [ErrBufferBusy] while a [Buffer.Write] or
// [Buffer.View] callback is running on in.
//
// The caller owns both buffers. Free the input when the call returns, and the
// output when done with it; AddCleanup is a backstop on each, not a plan.
func (h *Handle) CallBuffer(ctx context.Context, in *Buffer) (*Buffer, error) {
	if h == nil || h.state == nil {
		return nil, ErrNilHandle
	}
	if ctx == nil {
		return nil, ErrNilContext
	}
	if in == nil {
		return nil, ErrNilBuffer
	}
	if in.state == nil {
		return nil, errors.New("gusset: buffer is not initialized")
	}
	defer runtime.KeepAlive(in)
	rawInput, bufferID, err := h.state.prepareSubmitInput(nil, in, 0)
	if err != nil {
		runtime.KeepAlive(h)
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		runtime.KeepAlive(h)
		return nil, err
	}
	res, takeID, err := h.state.submitPreparedAndWait(ctx, rawInput, bufferID, in, nil)
	out, err := h.state.finishWaitBuffer(ctx, res, takeID, err)
	if out != nil {
		out.owner = h
	}
	runtime.KeepAlive(h)
	return out, err
}

// Submit submits a job asynchronously (accepts either []byte or *Buffer) and returns a ticket.
//
// Collect every ticket with Wait or WaitBuffer, or give it up with Discard. A
// finished job returns its pool permit before anyone Waits (DECISIONS
// 2026-09-30), so results accumulate on the handle until Wait, Discard or
// Close, up to a ceiling: [DefaultMaxUncollected] completed results, or
// whatever [WithMaxUncollected] set (0 removes the ceiling). At the ceiling
// Submit releases its pool permit and blocks until a Wait, WaitBuffer or
// Discard frees a slot (or the handle closes or is poisoned), so a single
// goroutine that Submits past the ceiling without collecting parks itself for
// good. The ceiling is soft by up to poolSize-1:
// the check is not atomic with the result being stored, so submitters already
// past it can still land their results. A ctx deadline (or cancel) is what ends
// the block, and the error then matches both [ErrTooManyUncollected] and
// ctx.Err(). Submit never returns [ErrTooManyUncollected] on its own.
//
// Submit returns [ErrBufferBusy], without running the job, while a
// [Buffer.Write] or [Buffer.View] callback is running on a *Buffer input. One
// buffer may be submitted any number of times at once.
//
// ctx only bounds Submit itself and stamps its deadline into the job. Cancelling
// ctx after Submit has returned does not cancel the job; only a [Handle.Wait]
// whose context ends asks the engine to stop it.
//
// A result over 4 KiB is held as Rust memory, which Go's GC pacer and
// GOMEMLIMIT do not see, so a fire-and-forget loop with the ceiling removed can
// exhaust memory long before the Go heap looks large.
func (h *Handle) Submit(ctx context.Context, in any) (uint64, error) {
	if h == nil || h.state == nil {
		return 0, ErrNilHandle
	}
	if ctx == nil {
		return 0, ErrNilContext
	}
	ticket, err := h.state.submit(ctx, in)
	runtime.KeepAlive(h)
	// A *Buffer argument is consumed for its id alone, so after that read nothing
	// references it and its AddCleanup backstop becomes eligible to run — freeing
	// the Rust buffer while, or before, Rust resolves the id. Keeping it alive until
	// submit has returned closes that window.
	runtime.KeepAlive(in)
	return ticket, err
}

// submit is the Submit(any) entry: it sorts the input by type and hands a
// typed pair to submitInput. Call and CallBuffer go to submitInput directly:
// passing a []byte through `any` boxed its slice header, one heap allocation
// on every Call (CallNoop 2 -> 3 allocs/op).
func (s *handleState) submit(ctx context.Context, in any) (uint64, error) {
	switch v := in.(type) {
	case []byte:
		return s.submitInput(ctx, v, nil, 0)
	case *Buffer:
		if v == nil {
			return 0, ErrNilBuffer
		}
		return s.submitInput(ctx, nil, v, 0)
	case nil:
		return s.submitInput(ctx, nil, nil, 0)
	default:
		return 0, errors.New("gusset: input must be []byte or *Buffer")
	}
}

// submitInput submits either inline bytes (buf == nil && spillBufID == 0), a
// caller *Buffer (buf != nil), or an internal auto-spilled Rust buffer ID
// (spillBufID != 0).
func (s *handleState) submitInput(ctx context.Context, raw []byte, buf *Buffer, spillBufID uint64) (uint64, error) {
	rawInput, bufferID, err := s.prepareSubmitInput(raw, buf, spillBufID)
	if err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	ticket, _, _, _, _, err := s.submitPrepared(ctx, rawInput, bufferID, buf, nil, false)
	return ticket, err
}

// submitPreparedAndWait is the fused synchronous submit-and-register path for
// Call, CallBytes, and CallBuffer. It registers s.pending[ticket] (or claims
// an already-completed result) inside the same s.mu lock hold that inserts
// s.semTickets[ticket], avoiding the extra lock acquisition of Wait.
func (s *handleState) submitPreparedAndWait(ctx context.Context, rawInput []byte, bufferID uint64, buf *Buffer, spill *callTiming) (callResult, uint64, error) {
	ticket, ticketCh, res, takeID, done, err := s.submitPrepared(ctx, rawInput, bufferID, buf, spill, true)
	if err != nil {
		return callResult{}, 0, err
	}
	if done {
		if res.err != nil {
			s.discardTake(takeID)
			return callResult{}, 0, res.err
		}
		return res, takeID, nil
	}
	return s.waitRegistered(ctx, ticket, ticketCh)
}

func (s *handleState) prepareSubmitInput(raw []byte, buf *Buffer, spillBufID uint64) ([]byte, uint64, error) {
	// Closed before poisoned: a poisoned handle that was then closed used to
	// answer ErrPoisoned, sending a caller whose policy is "on poison, close
	// and reopen" back to close a handle it had already closed.
	if s.closed.Load() || s.drainExited.Load() {
		return nil, 0, s.closedErr()
	}
	if s.poisoned.Load() {
		return nil, 0, errHandlePoisoned
	}

	var rawInput []byte
	var bufferID uint64

	if spillBufID != 0 {
		bufferID = spillBufID
	} else if buf == nil {
		if len(raw) > MaxInlineBytes {
			return nil, 0, ErrInputTooLarge
		}
		rawInput = raw
	} else {
		v := buf
		if v.state == nil {
			return nil, 0, errors.New("gusset: buffer is not initialized")
		}
		if v.freed.Load() || v.state.closed.Load() {
			// This handle closed since the check above: that is ErrClosed. A
			// freed buffer, or one from another closed handle, is not: the
			// handle being called is still open.
			if v.state == s && s.closed.Load() {
				return nil, 0, errBufferClosed
			}
			return nil, 0, errors.New("gusset: buffer is freed or closed")
		}
		if v.state != s {
			return nil, 0, errors.New("gusset: buffer belongs to a different handle")
		}
		if v.access.Load()&bufferWriting != 0 {
			// submitPrepared checks again. This one refuses a Submit made from
			// inside the buffer's own callback before it waits for a permit or
			// for room under maxUncollected, with the callback held open.
			return nil, 0, ErrBufferBusy
		}
		bufferID = v.id
		if bufferID == 0 {
			// A Go-heap result buffer (see waitBuffer): no Rust id to pass, so
			// its bytes travel inline. Id 0 used to mean "no input", which
			// silently ran the engine on nothing. Data and liveness are read
			// in a way a concurrent Free cannot tear: freed was checked above,
			// and an id-0 buffer's data is never written after construction
			// (Free leaves it; the memory is Go's). A Free racing this Submit
			// therefore sends the real bytes, never the nil that used to
			// arrive as empty input. No lock: any mutex on this path made
			// *Buffer escape, which boxed every Submit input on the heap
			// (SubmitWait 2 -> 3 allocs/op).
			data := v.data
			if len(data) > MaxInlineBytes {
				return nil, 0, errBufferInputTooLarge
			}
			rawInput = data
		}
	}

	return rawInput, bufferID, nil
}

// submitPrepared admits and submits one job. spill carries the start time and
// copy time of an auto-spilled input for the observer; it is nil for every
// other input and only read when the handle has an observer.
func (s *handleState) submitPrepared(ctx context.Context, rawInput []byte, bufferID uint64, buf *Buffer, spill *callTiming, syncWait bool) (uint64, chan callResult, callResult, uint64, bool, error) {
	// Fail fast when the caller's context is already cancelled or expired,
	// before running caller trace code or touching the semaphore.
	if err := ctx.Err(); err != nil {
		return 0, nil, callResult{}, 0, false, err
	}

	// Trace extractor/carrier and opcode before the permit: caller code may
	// panic or call runtime.Goexit, which cannot be recovered (see callHeaderIDs).
	header, err := callHeaderIDs(ctx, s.callFlags, s.defaultOpcode, s.allowedOpcodes, s.traceExtractor)
	if err != nil {
		return 0, nil, callResult{}, 0, false, err
	}

	// Acquire semaphore slot and enforce maxUncollected backpressure without
	// holding a pool permit across an unbounded uncollected wait. stopCh closes
	// on handle close, poison, or completion-reader exit.
	//
	// woken is set once this submitter has taken the one uncollectedCh signal.
	// If its context then ends before it is admitted, it passes the signal on:
	// the slot is still free, and no later claim may come to wake the next one.
	woken := false
	var timing callTiming
	var admitStart time.Time
	if s.observer != nil {
		admitStart = time.Now()
		if spill != nil {
			timing = *spill
		} else {
			timing.start = admitStart
		}
	}
	for {
		select {
		case s.sem <- struct{}{}:
		case <-ctx.Done():
			if woken {
				s.passOnUncollected()
			}
			return 0, nil, callResult{}, 0, false, ctx.Err()
		case <-s.stopCh:
			if s.closed.Load() || s.drainExited.Load() {
				return 0, nil, callResult{}, 0, false, s.closedErr()
			}
			return 0, nil, callResult{}, 0, false, errHandlePoisoned
		}

		// In Go, select chooses pseudo-randomly when multiple channels are ready.
		// If the context is already cancelled or expired, fail fast and release permit.
		if err := ctx.Err(); err != nil {
			<-s.sem
			if woken {
				s.passOnUncollected()
			}
			return 0, nil, callResult{}, 0, false, err
		}

		// drainExited again: a permit returned by a waiter told "handle closed"
		// wakes a parked submitter after the reader is gone, and admitting it ran
		// a job whose completion nobody would ever read.
		if s.closed.Load() || s.drainExited.Load() {
			<-s.sem
			return 0, nil, callResult{}, 0, false, s.closedErr()
		}
		if s.poisoned.Load() {
			<-s.sem
			return 0, nil, callResult{}, 0, false, errHandlePoisoned
		}

		if s.maxUncollected <= 0 {
			break
		}
		// Fast path: skip s.mu when below the uncollected ceiling and no other
		// submitters are parked waiting for a wakeup on uncollectedCh.
		if s.uncollectedWaiters.Load() == 0 && int(s.uncollectedCount.Load()) < s.maxUncollected {
			break
		}

		s.mu.Lock()
		if len(s.completed) < s.maxUncollected {
			if len(s.completed)+1 < s.maxUncollected {
				s.notifyUncollectedLocked()
			}
			s.mu.Unlock()
			break
		}
		s.uncollectedWaiters.Add(1)
		s.mu.Unlock()
		// Release the permit before blocking on uncollected completions so
		// parked submitters cannot starve active workers or other callers.
		<-s.sem

		for {
			if s.closed.Load() || s.drainExited.Load() {
				s.uncollectedWaiters.Add(-1)
				return 0, nil, callResult{}, 0, false, s.closedErr()
			}
			if s.poisoned.Load() {
				s.uncollectedWaiters.Add(-1)
				return 0, nil, callResult{}, 0, false, errHandlePoisoned
			}
			s.mu.Lock()
			below := len(s.completed) < s.maxUncollected
			s.mu.Unlock()
			if below {
				s.uncollectedWaiters.Add(-1)
				break
			}
			select {
			case <-s.uncollectedCh:
				woken = true
			case <-ctx.Done():
				s.uncollectedWaiters.Add(-1)
				// woken here means an earlier signal was spent on a slot that
				// another submitter took first, so there may be none to pass on;
				// a spare signal only makes one parked submitter look again.
				if woken {
					s.passOnUncollected()
				}
				return 0, nil, callResult{}, 0, false, fmt.Errorf("%w: %w", ErrTooManyUncollected, ctx.Err())
			case <-s.stopCh:
				s.uncollectedWaiters.Add(-1)
				if s.closed.Load() || s.drainExited.Load() {
					return 0, nil, callResult{}, 0, false, s.closedErr()
				}
				return 0, nil, callResult{}, 0, false, errHandlePoisoned
			}
		}
	}

	if s.observer != nil {
		timing.semWait = time.Since(admitStart)
	}

	stampTimeout(ctx, &header)
	if !s.enterCgo() {
		<-s.sem
		return 0, nil, callResult{}, 0, false, ErrClosed
	}
	if s.poisoned.Load() {
		s.cgoMu.RUnlock()
		<-s.sem
		return 0, nil, callResult{}, 0, false, errHandlePoisoned
	}
	if buf != nil {
		if !buf.beginSubmit() {
			s.cgoMu.RUnlock()
			<-s.sem
			if woken {
				s.passOnUncollected()
			}
			return 0, nil, callResult{}, 0, false, ErrBufferBusy
		}
	}
	ticket, err := ffi.Submit(s.ptr, header, rawInput, bufferID)
	if err != nil {
		if buf != nil {
			buf.endSubmit()
		}
		s.cgoMu.RUnlock()
		<-s.sem
		if errors.Is(err, ErrPanic) || errors.Is(err, ErrPoisoned) {
			s.latchPoisoned()
		}
		return 0, nil, callResult{}, 0, false, err
	}

	s.mu.Lock()
	// The reader can deliver this ticket before we get here: the worker ran
	// between gusset_submit returning and this insert. deliver stored the
	// result and left the permit, because the ticket was not in semTickets
	// yet. Give the permit back now so a fire-and-forget Submit does not hold
	// it for the life of the handle, and skip registering an in-flight pin.
	var (
		releaseNow     bool
		ticketCh       chan callResult
		immediateRes   callResult
		immediateTake  uint64
		immediateDone  bool
		earlyErr       error
		sendBestCancel bool
	)
	if res, done := s.completed[ticket]; done {
		releaseNow = true
		if syncWait {
			delete(s.completed, ticket)
			s.uncollectedCount.Store(int32(len(s.completed)))
			s.notifyUncollectedLocked()
			immediateRes = res
			immediateTake = s.popTakeIDLocked(ticket)
			immediateDone = true
		}
	} else {
		s.semTickets[ticket] = struct{}{}
		if trackID := buf.trackingID(); trackID != 0 {
			if s.inFlightIDs == nil {
				s.inFlightIDs = make(map[uint64]uint64)
				s.inFlightIDCounts = make(map[uint64]int32)
			}
			s.inFlightIDs[ticket] = trackID
			s.inFlightIDCounts[trackID]++
			s.hasInFlightIDs.Store(true)
		}
		if syncWait {
			if s.closed.Load() || s.drainExited.Load() {
				s.markAbandonedLocked(ticket)
				earlyErr = s.closedErr()
			} else if ctxErr := ctx.Err(); ctxErr != nil {
				s.markAbandonedLocked(ticket)
				earlyErr = ctxErr
				sendBestCancel = true
			} else {
				ticketCh = s.waitChanLocked()
				s.pending[ticket] = ticketCh
			}
		}
	}
	if buf != nil {
		buf.endSubmit()
	}
	var hasDeferredObs bool
	var deferredObs pendingObservation
	if s.observer != nil {
		if obs, ok := s.pendingObserve[ticket]; ok {
			delete(s.pendingObserve, ticket)
			deferredObs = obs
			hasDeferredObs = true
		} else {
			s.callTimings[ticket] = timing
		}
	}
	if releaseNow {
		// Under mu, with the pendingObserve entry above: the observer's InFlight
		// must see both or neither. Never blocks, this call holds the permit.
		<-s.sem
	}
	s.mu.Unlock()
	s.cgoMu.RUnlock()
	if hasDeferredObs {
		deferredObs.stats.SpillDuration = timing.spillDur
		deferredObs.stats.SemWait = timing.semWait
		if d := deferredObs.completedAt.Sub(timing.start); d > 0 {
			deferredObs.stats.TotalDuration = d
		}
		s.invokeObserver(deferredObs.stats)
	}
	if earlyErr != nil {
		if sendBestCancel && s.enterCgo() {
			_ = ffi.Cancel(s.ptr, ticket)
			s.cgoMu.RUnlock()
		}
		return 0, nil, callResult{}, 0, false, earlyErr
	}

	return ticket, ticketCh, immediateRes, immediateTake, immediateDone, nil
}
