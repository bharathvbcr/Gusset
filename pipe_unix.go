//go:build linux || darwin

package gusset

import (
	"fmt"
	"os"
	"syscall"
)

// setNonblock is syscall.SetNonblock, replaceable so a test can fail the call
// Open makes on the duplicated completion-pipe write end.
var setNonblock = syscall.SetNonblock

// openCompletionPipe creates a POSIX pipe for completion signaling.
// The read end stays with Go (polled by the netpoller); the duplicated write
// descriptor is returned as a uintptr for Rust to own and close.
func openCompletionPipe() (*os.File, uintptr, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, 0, err
	}

	// Duplicate write descriptor so Rust owns an independent OS descriptor.
	//
	// Dup does not carry close-on-exec over, and a child process that inherits
	// the write end keeps the pipe open after Rust closes its copy: drainPipe
	// never sees EOF and Close blocks until that child exits. ForkLock stops a
	// concurrent exec from forking between the dup and the flag.
	syscall.ForkLock.RLock()
	writeFD, err := syscall.Dup(int(w.Fd()))
	if err == nil {
		syscall.CloseOnExec(writeFD)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		_ = r.Close()
		_ = w.Close()
		return nil, 0, err
	}
	_ = w.Close()
	if err := setNonblock(writeFD, true); err != nil {
		// Rust would get a blocking write end, and a full pipe would block a
		// worker inside write. Nothing else exists yet to unwind.
		_ = r.Close()
		_ = syscall.Close(writeFD)
		return nil, 0, fmt.Errorf("gusset: set completion pipe non-blocking: %w", err)
	}
	return r, uintptr(writeFD), nil
}

func closeWakeHandle(h uintptr) {
	_ = syscall.Close(int(h))
}

func supportsCompletionRing(r *os.File) bool {
	_, err := r.SyscallConn()
	return err == nil
}
