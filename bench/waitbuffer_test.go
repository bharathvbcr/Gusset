//lint:file-ignore SA1019 Buffer.Bytes is deprecated in favor of Read/Write; kept for backward-compatibility tests.
package bench_test

//lint:file-ignore SA1019 exercises deprecated Buffer.Bytes for backward compatibility

import (
	"context"
	"fmt"
	"testing"

	"github.com/bharathvbcr/gusset"
)

// BenchmarkGussetWaitBuffer measures Submit + WaitBuffer + Free across the
// result-size boundaries: 0B (empty), 48B and 80B (inline completion record),
// 81B..4096B (copied into Go memory, ID() == 0), and 4097B
// (promoted Rust-owned Buffer, ID() != 0).
//
// Each sub-benchmark also reports rustbacked/op, the share of results whose
// Buffer owns Rust memory (Buffer.ID() != 0). It is what tells two builds
// apart by path rather than only by time: a change to how WaitBuffer carries
// a small result moves it between 0 and 1, and a run that did not move it
// has not measured the change.
func BenchmarkGussetWaitBuffer(b *testing.B) {
	for _, n := range []int{0, 48, 80, 81, 256, 1024, 4096, 4097} {
		b.Run(fmt.Sprintf("%dB", n), func(b *testing.B) {
			h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
			if err != nil {
				b.Fatalf("Open failed: %v", err)
			}
			defer h.Close()

			in, release := echoInput(b, h, n)
			defer release()

			ctx := context.Background()
			var rustBacked int

			b.ReportAllocs()
			b.ResetTimer()

			for i := 0; i < b.N; i++ {
				ticket, err := h.Submit(ctx, in)
				if err != nil {
					b.Fatalf("Submit failed: %v", err)
				}
				out, err := h.WaitBuffer(ctx, ticket)
				if err != nil {
					b.Fatalf("WaitBuffer failed: %v", err)
				}
				if got := len(out.Bytes()); got != n {
					b.Fatalf("WaitBuffer returned %d bytes, want %d", got, n)
				}
				if out.ID() != 0 {
					rustBacked++
				}
				if err := out.Free(); err != nil {
					b.Fatalf("Free failed: %v", err)
				}
			}

			b.StopTimer()
			b.ReportMetric(float64(rustBacked)/float64(b.N), "rustbacked/op")
		})
	}
}
