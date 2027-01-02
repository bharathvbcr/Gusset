//go:build windows

package gusset

import (
	"errors"
	"io"
	"syscall"
	"time"
	"unsafe"
)

const (
	winErrBrokenPipe       = syscall.Errno(109)
	winErrPipeNotConnected = syscall.Errno(233)
)

// peekPipeAvailable checks how many bytes are buffered in the Windows named
// pipe without blocking. Returns (0, io.EOF) when the write end is closed.
func peekPipeAvailable(f interface{ Fd() uintptr }) (uint32, error) {
	var avail uint32
	r1, _, callErr := procPeekNamedPipe.Call(
		f.Fd(),
		0,
		0,
		0,
		uintptr(unsafe.Pointer(&avail)),
		0,
	)
	if r1 == 0 {
		if callErr == winErrBrokenPipe || callErr == winErrPipeNotConnected {
			return 0, io.EOF
		}
		return 0, callErr
	}
	return avail, nil
}

// fill reads completion bytes from the overlapped Win32 named pipe.
//
// In readNow mode it checks PeekNamedPipe and returns immediately with 0 bytes
// when empty. In readSpin mode it polls PeekNamedPipe briefly up to spinBudget.
// Otherwise it blocks in tr.f.Read, which uses Go's IOCP netpoller without
// pinning an OS thread (I4).
func (tr *ticketReader) fill(p []byte) (int, error) {
	if tr.readMode == readNow {
		avail, err := peekPipeAvailable(tr.f)
		if err != nil {
			return 0, err
		}
		if avail == 0 {
			return 0, nil
		}
		toRead := min(len(p), int(avail))
		n, err := tr.f.Read(p[:toRead])
		if err != nil && (errors.Is(err, winErrBrokenPipe) || errors.Is(err, winErrPipeNotConnected)) {
			return n, io.EOF
		}
		return n, err
	}

	if tr.readMode == readSpin && !tr.noSpin && !tr.lastTicket.IsZero() {
		budget := tr.spinBudget()
		for time.Since(tr.lastTicket) < budget {
			avail, err := peekPipeAvailable(tr.f)
			if err != nil {
				return 0, err
			}
			if avail > 0 {
				toRead := min(len(p), int(avail))
				n, rerr := tr.f.Read(p[:toRead])
				if rerr != nil && (errors.Is(rerr, winErrBrokenPipe) || errors.Is(rerr, winErrPipeNotConnected)) {
					return n, io.EOF
				}
				return n, rerr
			}
			tr.pollPause()
		}
	}

	n, err := tr.f.Read(p)
	if err != nil && (errors.Is(err, winErrBrokenPipe) || errors.Is(err, winErrPipeNotConnected)) {
		return n, io.EOF
	}
	return n, err
}

// readOnce is unused on Windows (IOCP reads go through os.File.Read + PeekNamedPipe).
func (tr *ticketReader) readOnce(_ uintptr) bool {
	return true
}
