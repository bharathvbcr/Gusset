//go:build windows

package gusset

import (
	"fmt"
	"os"
	"sync/atomic"
	"syscall"
	"unsafe"
)

var (
	kernel32DLL         = syscall.NewLazyDLL("kernel32.dll")
	procCreateNamedPipe = kernel32DLL.NewProc("CreateNamedPipeW")
	procCreateFileW     = kernel32DLL.NewProc("CreateFileW")
	procPeekNamedPipe   = kernel32DLL.NewProc("PeekNamedPipe")
)

const (
	pipeAccessInbound         = 0x00000001
	fileFlagOverlapped        = 0x40000000
	fileFlagFirstPipeInstance = 0x00080000
	pipeTypeByte              = 0x00000000
	pipeReadModeByte          = 0x00000000
	pipeWait                  = 0x00000000
	winPipeBufferBytes        = 64 * 1024
)

var nextWinPipeID atomic.Uint64

// openCompletionPipe creates a Win32 overlapped named pipe pair for completion
// signaling (I4).
//
// The server (read) end is opened with FILE_FLAG_OVERLAPPED and wrapped in
// os.NewFile, which automatically registers it with Go's IOCP netpoller so
// drainPipe parks without pinning an OS thread. The client (write) end is
// handed to Rust as a pointer-sized HANDLE; Rust switches it to PIPE_NOWAIT
// and owns its lifetime via CloseHandle.
func openCompletionPipe() (*os.File, uintptr, error) {
	id := nextWinPipeID.Add(1)
	name := fmt.Sprintf(`\\.\pipe\gusset-%d-%d`, os.Getpid(), id)
	nameUTF16, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return nil, 0, fmt.Errorf("gusset: encode pipe name: %w", err)
	}

	serverHandle, _, callErr := procCreateNamedPipe.Call(
		uintptr(unsafe.Pointer(nameUTF16)),
		pipeAccessInbound|fileFlagOverlapped|fileFlagFirstPipeInstance,
		pipeTypeByte|pipeReadModeByte|pipeWait,
		1,
		winPipeBufferBytes,
		winPipeBufferBytes,
		0,
		0,
	)
	if syscall.Handle(serverHandle) == syscall.InvalidHandle {
		return nil, 0, fmt.Errorf("gusset: CreateNamedPipeW: %w", callErr)
	}

	clientHandle, _, callErr := procCreateFileW.Call(
		uintptr(unsafe.Pointer(nameUTF16)),
		syscall.GENERIC_WRITE,
		0,
		0,
		syscall.OPEN_EXISTING,
		syscall.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if syscall.Handle(clientHandle) == syscall.InvalidHandle {
		_ = syscall.CloseHandle(syscall.Handle(serverHandle))
		return nil, 0, fmt.Errorf("gusset: CreateFileW on completion pipe: %w", callErr)
	}

	readFile := os.NewFile(serverHandle, name)
	if readFile == nil {
		_ = syscall.CloseHandle(syscall.Handle(serverHandle))
		_ = syscall.CloseHandle(syscall.Handle(clientHandle))
		return nil, 0, fmt.Errorf("gusset: os.NewFile returned nil for completion pipe")
	}

	return readFile, clientHandle, nil
}

func closeWakeHandle(h uintptr) {
	if h != 0 && syscall.Handle(h) != syscall.InvalidHandle {
		_ = syscall.CloseHandle(syscall.Handle(h))
	}
}

func supportsCompletionRing(_ *os.File) bool {
	return true
}
