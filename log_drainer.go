package gusset

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"reflect"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// logDrainerBufSize matches Rust's 64 KiB LOG_RING_CAPACITY so a single
// DrainLogs call can empty the entire ring without per-poll heap allocations.
const logDrainerBufSize = 65536

const (
	// defaultMaxDrainBytes bounds a single Flush/FlushContext/Close drain to
	// one 64 KiB snapshot matching Rust's LOG_RING_CAPACITY.
	defaultMaxDrainBytes = logDrainerBufSize
	// defaultMaxDrainRounds bounds a single default drain to one snapshot round.
	defaultMaxDrainRounds = 1
)

// LogDrainerOption configures [LogDrainer] draining budgets.
type LogDrainerOption func(*logDrainerConfig)

type logDrainerConfig struct {
	maxDrainBytes     int
	maxDrainBytesSet  bool
	maxDrainRounds    int
	maxDrainRoundsSet bool
}

// WithMaxDrainBytes sets how many bytes a single [LogDrainer.Flush],
// [LogDrainer.FlushContext], [LogDrainer.Close], or [LogDrainer.CloseContext]
// call drains from the Rust log ring before it stops.
//
// The limit is soft. It is checked between reads, and a read always takes
// whole lines, up to 64 KiB, so that no record is split. A call can therefore
// pass n by less than one read; an n below 64 KiB does not shrink the read.
//
// Non-positive values (n <= 0) are clamped to the default bounded 64 KiB
// snapshot budget so callers cannot reintroduce an unbounded drain loop.
func WithMaxDrainBytes(n int) LogDrainerOption {
	return func(c *logDrainerConfig) {
		if n <= 0 {
			c.maxDrainBytes = defaultMaxDrainBytes
			c.maxDrainBytesSet = false
			return
		}
		c.maxDrainBytes = n
		c.maxDrainBytesSet = true
	}
}

// WithMaxDrainRounds sets the maximum number of reads, of up to 64 KiB each,
// that a single [LogDrainer.Flush], [LogDrainer.FlushContext],
// [LogDrainer.Close], or [LogDrainer.CloseContext] call may perform.
//
// Non-positive values (n <= 0) are clamped to the default single-round snapshot
// budget so callers cannot reintroduce an unbounded drain loop.
func WithMaxDrainRounds(n int) LogDrainerOption {
	return func(c *logDrainerConfig) {
		if n <= 0 {
			c.maxDrainRounds = defaultMaxDrainRounds
			c.maxDrainRoundsSet = false
			return
		}
		c.maxDrainRounds = n
		c.maxDrainRoundsSet = true
	}
}

// optUint64 decodes an optional JSON uint64 without allocating a heap pointer.
type optUint64 struct {
	v   uint64
	set bool
}

func (o *optUint64) UnmarshalJSON(b []byte) error {
	if bytes.Equal(b, []byte("null")) {
		o.v, o.set = 0, false
		return nil
	}
	v, err := strconv.ParseUint(string(b), 10, 64)
	if err != nil {
		return err
	}
	o.v, o.set = v, true
	return nil
}

// optUint32 decodes an optional JSON uint32 without allocating a heap pointer.
type optUint32 struct {
	v   uint32
	set bool
}

func (o *optUint32) UnmarshalJSON(b []byte) error {
	if bytes.Equal(b, []byte("null")) {
		o.v, o.set = 0, false
		return nil
	}
	v, err := strconv.ParseUint(string(b), 10, 32)
	if err != nil {
		return err
	}
	o.v, o.set = uint32(v), true
	return nil
}

type rustLogRecord struct {
	TsNS     int64     `json:"ts_ns"`
	Level    string    `json:"level"`
	Msg      string    `json:"msg"`
	TraceID  string    `json:"trace_id"`
	SpanID   string    `json:"span_id"`
	HandleID optUint64 `json:"handle_id"`
	Opcode   optUint32 `json:"opcode"`
	Ticket   optUint64 `json:"ticket"`
}

// LogDrainer polls Gusset's Rust log ring using a fixed reusable buffer,
// parses JSONL records emitted by the runtime, and forwards structured
// [slog.Record] entries to a caller-supplied [slog.Handler].
//
// Plain-text or truncated lines that are not valid JSON objects are forwarded
// cleanly as raw messages at [slog.LevelInfo].
//
// The methods are safe for concurrent use. One call at a time reads the ring
// and delivers what it read, and the others wait for it, so the handler gets
// records one at a time and in ring order.
//
// The handler may call these methods on the drainer that is running it. A
// flush then returns 0 and leaves the ring to the next flush, and a close is
// completed by the call that is running the handler, as [LogDrainer.CloseContext]
// describes. The same goes for another LogDrainer that is delivering at that
// moment. This holds on the goroutine that called the handler only. A handler
// that makes the call on another goroutine and waits for it waits for itself:
// FlushContext and CloseContext return when their context ends, and Flush and
// Close never do.
type LogDrainer struct {
	handler slog.Handler
	drainFn func([]byte) int

	maxDrainBytes  int
	maxDrainRounds int

	// delivering holds one token while a call reads the ring and runs the
	// handler. It is a channel, not a mutex, so a context can bound the wait.
	// It guards buf and entry.
	delivering chan struct{}
	buf        []byte
	entry      rustLogRecord

	stopCh   chan struct{}
	stopOnce sync.Once
	doneCh   chan struct{}

	// closeAsked is set by a close that could not wait because it was called
	// from a handler. The call holding delivering then does the final drain.
	closeAsked atomic.Bool
	// closed is set, with delivering held, once a final drain has completed.
	closed atomic.Bool
}

// NewLogDrainer creates a [LogDrainer] that forwards drained Rust diagnostics
// to handler. If handler is nil, slog.Default().Handler() is used.
//
// When interval > 0, a background goroutine polls [DrainLogs] on that cadence
// until [LogDrainer.Close] or [LogDrainer.CloseContext] is called. When
// interval <= 0, no background goroutine is started and callers drive draining
// via [LogDrainer.Flush], [LogDrainer.FlushContext], [LogDrainer.Close], and
// [LogDrainer.CloseContext].
//
// Optional [LogDrainerOption] values bound each drain call. When omitted, each
// drain defaults to a single 64 KiB snapshot matching Rust's LOG_RING_CAPACITY.
func NewLogDrainer(handler slog.Handler, interval time.Duration, opts ...LogDrainerOption) *LogDrainer {
	return newLogDrainer(handler, interval, DrainLogs, opts...)
}

func newLogDrainer(handler slog.Handler, interval time.Duration, drainFn func([]byte) int, opts ...LogDrainerOption) *LogDrainer {
	if handler == nil {
		handler = slog.Default().Handler()
	}
	if drainFn == nil {
		drainFn = DrainLogs
	}
	var cfg logDrainerConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	var maxBytes, maxRounds int
	switch {
	case !cfg.maxDrainBytesSet && !cfg.maxDrainRoundsSet:
		maxBytes = defaultMaxDrainBytes
		maxRounds = defaultMaxDrainRounds
	case cfg.maxDrainBytesSet && !cfg.maxDrainRoundsSet:
		maxBytes = cfg.maxDrainBytes
		// Every non-empty drain round consumes at least 1 byte, so capping
		// rounds at maxBytes preserves termination without cutting off small
		// chunks before maxBytes is reached.
		maxRounds = cfg.maxDrainBytes
	case !cfg.maxDrainBytesSet && cfg.maxDrainRoundsSet:
		maxRounds = cfg.maxDrainRounds
		if maxRounds > math.MaxInt/logDrainerBufSize {
			maxBytes = math.MaxInt
		} else {
			maxBytes = maxRounds * logDrainerBufSize
		}
	default:
		maxBytes = cfg.maxDrainBytes
		maxRounds = cfg.maxDrainRounds
	}

	d := &LogDrainer{
		handler:        handler,
		drainFn:        drainFn,
		maxDrainBytes:  maxBytes,
		maxDrainRounds: maxRounds,
		delivering:     make(chan struct{}, 1),
		buf:            make([]byte, logDrainerBufSize),
		stopCh:         make(chan struct{}),
	}
	if interval > 0 {
		d.doneCh = make(chan struct{})
		go d.run(interval)
	}
	return d
}

func (d *LogDrainer) signalStop() {
	d.stopOnce.Do(func() {
		close(d.stopCh)
	})
}

func (d *LogDrainer) run(interval time.Duration) {
	defer close(d.doneCh)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			_, _ = d.flush(context.Background(), d.stopCh)
		case <-d.stopCh:
			return
		}
	}
}

// Flush drains buffered lines from the Rust log ring up to the configured
// drain budget (defaulting to a single 64 KiB snapshot) and forwards them to
// the configured [slog.Handler]. It returns the number of log lines emitted.
//
// When the ring is empty, Flush performs zero heap allocations.
func (d *LogDrainer) Flush() int {
	n, _ := d.FlushContext(context.Background())
	return n
}

// FlushContext drains buffered lines from the Rust log ring up to the
// configured drain budget or until ctx ends. It passes ctx to the configured
// [slog.Handler] and returns the number of log lines emitted along with any
// context error that interrupted draining.
//
// ctx bounds the wait for another flush and is checked before each read. Once
// a read has taken lines out of the ring they are all delivered, so a slow
// handler can hold FlushContext past the end of ctx.
//
// When the ring is empty, FlushContext performs zero heap allocations.
func (d *LogDrainer) FlushContext(ctx context.Context) (int, error) {
	if d == nil {
		return 0, nil
	}
	if ctx == nil {
		return 0, ErrNilContext
	}
	return d.flush(ctx, nil)
}

// flush waits for its turn and drains once. A close of stop ends it between
// two reads; nil never does.
func (d *LogDrainer) flush(ctx context.Context, stop <-chan struct{}) (int, error) {
	if !d.tryDeliver() {
		if insideDelivery() {
			return 0, ctx.Err()
		}
		if err := d.waitDeliver(ctx); err != nil {
			return 0, err
		}
	}
	total, err := d.drain(ctx, stop, false)
	return total + d.finishAskedClose(ctx), err
}

// finishAskedClose does the final drain of a close that the handler asked for
// during a delivery. It is called after the token is given back, so a request
// that found the token taken is seen here or by the call that took the token
// next. That close has already returned nil, so ctx ending does not cancel the
// drain; the budget still bounds it.
func (d *LogDrainer) finishAskedClose(ctx context.Context) int {
	total := 0
	for d.closeAsked.Load() && !d.closed.Load() && d.tryDeliver() {
		n, _ := d.drain(context.WithoutCancel(ctx), nil, true)
		total += n
	}
	return total
}

// tryDeliver takes the delivering token if it is free.
func (d *LogDrainer) tryDeliver() bool {
	select {
	case d.delivering <- struct{}{}:
		return true
	default:
		return false
	}
}

// waitDeliver takes the delivering token, or returns ctx's error.
func (d *LogDrainer) waitDeliver(ctx context.Context) error {
	select {
	case d.delivering <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// drain reads and delivers up to the budget. The caller holds the delivering
// token and drain gives it back, also when the handler panics. A final drain
// that runs to its end marks the drainer closed; one that ctx interrupts does
// not, so a later close drains again.
//
// insideDelivery looks for drain's own stack frame, hence noinline.
//
//go:noinline
func (d *LogDrainer) drain(ctx context.Context, stop <-chan struct{}, final bool) (int, error) {
	defer func() { <-d.delivering }()
	total := 0
	bytesDrained := 0
	for rounds := 0; rounds < d.maxDrainRounds && bytesDrained < d.maxDrainBytes; rounds++ {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		select {
		case <-stop:
			return total, nil
		default:
		}

		// Always the whole buffer, which holds the whole ring: a read cut to
		// the budget left would make Rust's drain_cut split a line.
		n := min(d.drainFn(d.buf), len(d.buf))
		if n <= 0 {
			break
		}
		bytesDrained += n
		total += d.emitChunk(ctx, d.buf[:n])
	}
	if final {
		d.closed.Store(true)
	}
	return total, nil
}

// insideDelivery reports whether the calling goroutine is running the handler
// of a LogDrainer, this one or another. Waiting for a delivery there could be
// waiting for itself. It walks the stack, so callers use it only when the
// token is taken or on close.
func insideDelivery() bool {
	self := reflect.ValueOf((*LogDrainer).drain).Pointer()
	var pcs [64]uintptr
	for skip := 2; ; skip += len(pcs) {
		n := runtime.Callers(skip, pcs[:])
		if n == 0 {
			return false
		}
		frames := runtime.CallersFrames(pcs[:n])
		for more := true; more; {
			var f runtime.Frame
			f, more = frames.Next()
			if f.Entry == self {
				return true
			}
		}
	}
}

func (d *LogDrainer) emitChunk(ctx context.Context, chunk []byte) int {
	emitted := 0
	for len(chunk) > 0 {
		var line []byte
		if idx := bytes.IndexByte(chunk, '\n'); idx >= 0 {
			line = chunk[:idx]
			chunk = chunk[idx+1:]
		} else {
			line = chunk
			chunk = nil
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if len(line) == 0 {
			continue
		}
		d.emitLine(ctx, line)
		emitted++
	}
	return emitted
}

func (d *LogDrainer) emitLine(ctx context.Context, line []byte) {
	if line[0] == '{' {
		d.entry = rustLogRecord{}
		if err := json.Unmarshal(line, &d.entry); err == nil {
			level := parseRustLogLevel(d.entry.Level)
			if !d.handler.Enabled(ctx, level) {
				return
			}
			ts := time.Now()
			if d.entry.TsNS > 0 {
				ts = time.Unix(0, d.entry.TsNS)
			}
			rec := slog.NewRecord(ts, level, d.entry.Msg, 0)
			var attrs [5]slog.Attr
			n := 0
			if d.entry.TraceID != "" {
				attrs[n] = slog.String("trace_id", d.entry.TraceID)
				n++
			}
			if d.entry.SpanID != "" {
				attrs[n] = slog.String("span_id", d.entry.SpanID)
				n++
			}
			if d.entry.HandleID.set {
				attrs[n] = slog.Uint64("handle_id", d.entry.HandleID.v)
				n++
			}
			if d.entry.Opcode.set {
				attrs[n] = slog.Uint64("opcode", uint64(d.entry.Opcode.v))
				n++
			}
			if d.entry.Ticket.set {
				attrs[n] = slog.Uint64("ticket", d.entry.Ticket.v)
				n++
			}
			if n > 0 {
				rec.AddAttrs(attrs[:n]...)
			}
			_ = d.handler.Handle(ctx, rec)
			return
		}
	}

	if !d.handler.Enabled(ctx, slog.LevelInfo) {
		return
	}
	rec := slog.NewRecord(time.Now(), slog.LevelInfo, string(line), 0)
	_ = d.handler.Handle(ctx, rec)
}

func parseRustLogLevel(s string) slog.Level {
	switch s {
	case "DEBUG":
		return slog.LevelDebug
	case "INFO":
		return slog.LevelInfo
	case "WARN", "WARNING":
		return slog.LevelWarn
	case "ERROR":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// Close stops the background polling goroutine (if any) and flushes remaining
// buffered log records up to the configured drain budget. Calling Close more
// than once is safe. It is [LogDrainer.CloseContext] without a deadline.
func (d *LogDrainer) Close() error {
	return d.CloseContext(context.Background())
}

// CloseContext stops the background polling goroutine (if any) and performs a
// final bounded drain of remaining buffered log records, returning ctx.Err()
// if ctx ends before the background goroutine exits or the final drain
// finishes. As in [LogDrainer.FlushContext], ctx does not interrupt the
// delivery of lines already read.
//
// The drainer is closed once a final drain has completed. Until then every
// close waits for the one in progress and, if that one was interrupted, drains
// again; afterwards a close returns nil at once. Flush still works on a closed
// drainer.
//
// Called from the handler of a LogDrainer, CloseContext and Close do not wait
// for a delivery in progress. They stop the polling and return nil, and the
// goroutine that is delivering does the final drain after the handler returns.
// To learn that it has finished, close again from outside the handler.
func (d *LogDrainer) CloseContext(ctx context.Context) error {
	if d == nil {
		return nil
	}
	if ctx == nil {
		return ErrNilContext
	}
	d.signalStop()

	if insideDelivery() {
		// Ask before trying the token: see flush.
		d.closeAsked.Store(true)
		if d.closed.Load() {
			return nil
		}
		if !d.tryDeliver() {
			return ctx.Err()
		}
	} else {
		if d.doneCh != nil {
			select {
			case <-d.doneCh:
			default:
				select {
				case <-d.doneCh:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}
		if d.closed.Load() {
			return nil
		}
		if err := d.waitDeliver(ctx); err != nil {
			return err
		}
	}
	if d.closed.Load() {
		<-d.delivering
		return nil
	}
	_, err := d.drain(ctx, nil, true)
	d.finishAskedClose(ctx)
	return err
}
