//! Windows low-level system interfaces: VEH + stack guarantee, named pipe
//! completion writes, stack limit read-back, and Win32 HANDLE ownership (I4, I5, R8).
#![allow(unsafe_code)]

use std::io::{Error, ErrorKind, Result};
use std::ptr;
use std::sync::OnceLock;
use std::sync::atomic::AtomicUsize;

use super::{TORN_WRITE_DEADLINE, WRITE_TICKET_MAX_BACKOFF};

/// Pointer-sized completion wake handle on Windows (`HANDLE` as `uintptr_t`).
pub type WakeHandle = usize;

/// Atomic storage for [`WakeHandle`].
pub(crate) type AtomicWakeHandle = AtomicUsize;

/// Sentinel value indicating no owned Win32 `HANDLE` (`INVALID_HANDLE_VALUE`).
pub const INVALID_WAKE_HANDLE: WakeHandle = usize::MAX;

/// Reports whether `handle` is neither NULL nor `INVALID_HANDLE_VALUE`.
#[inline]
pub fn is_valid_wake_handle(handle: WakeHandle) -> bool {
    handle != 0 && handle != INVALID_WAKE_HANDLE
}

type WinHandle = *mut libc::c_void;
type Bool = i32;
type Dword = u32;
type Ulong = u32;
type UlongPtr = usize;
type Long = i32;

const FILE_TYPE_PIPE: Dword = 0x0003;
const PIPE_NOWAIT: Dword = 0x0000_0001;
const ERROR_PIPE_BUSY: i32 = 231;
const ERROR_IO_PENDING: i32 = 997;
const EXCEPTION_CONTINUE_SEARCH: Long = 0;
const STATUS_STACK_OVERFLOW: Dword = 0xC000_00FD;

/// Minimum reserved stack guarantee for Windows worker threads (64 KiB),
/// matching `SIGALTSTACK_MIN` on Unix so exception handlers can run when the
/// guard page is hit (I5/R8).
pub const SIGALTSTACK_MIN: usize = 64 * 1024;

#[repr(C)]
pub(self) struct SystemInfo {
    dw_oem_id: Dword,
    dw_page_size: Dword,
    lp_minimum_application_address: *mut libc::c_void,
    lp_maximum_application_address: *mut libc::c_void,
    dw_active_processor_mask: UlongPtr,
    dw_number_of_processors: Dword,
    dw_processor_type: Dword,
    dw_allocation_granularity: Dword,
    w_processor_level: u16,
    w_processor_revision: u16,
}

#[repr(C)]
pub(self) struct ExceptionRecord {
    exception_code: Dword,
    exception_flags: Dword,
    exception_record: *mut ExceptionRecord,
    exception_address: *mut libc::c_void,
    number_parameters: Dword,
}

#[repr(C)]
pub(self) struct ExceptionPointers {
    exception_record: *mut ExceptionRecord,
    context_record: *mut libc::c_void,
}

type VectoredExceptionHandler = unsafe extern "system" fn(*mut ExceptionPointers) -> Long;

#[link(name = "kernel32")]
unsafe extern "system" {
    fn GetCurrentThreadStackLimits(low_limit: *mut UlongPtr, high_limit: *mut UlongPtr);
    fn SetThreadStackGuarantee(stack_size_in_bytes: *mut Ulong) -> Bool;
    fn AddVectoredExceptionHandler(
        first: Ulong,
        handler: VectoredExceptionHandler,
    ) -> *mut libc::c_void;
    fn GetSystemInfo(lp_system_info: *mut SystemInfo);
    fn GetFileType(h_file: WinHandle) -> Dword;
    fn GetHandleInformation(h_object: WinHandle, lpdw_flags: *mut Dword) -> Bool;
    fn SetNamedPipeHandleState(
        h_named_pipe: WinHandle,
        lp_mode: *const Dword,
        lp_max_collection_count: *const Dword,
        lp_collect_data_timeout: *const Dword,
    ) -> Bool;
    fn WriteFile(
        h_file: WinHandle,
        lp_buffer: *const libc::c_void,
        n_number_of_bytes_to_write: Dword,
        lp_number_of_bytes_written: *mut Dword,
        lp_overlapped: *mut libc::c_void,
    ) -> Bool;
    fn CloseHandle(h_object: WinHandle) -> Bool;
}

/// Vectored Exception Handler registered once for Gusset worker threads (I5).
///
/// Mirrors the Unix `sigaltstack` contract: guarantees exception dispatch can
/// execute on the reserved guard-page margin (`SetThreadStackGuarantee`) and
/// forwards `STATUS_STACK_OVERFLOW` to the host/default handler so stack
/// overflows terminate deterministically rather than corrupting memory.
unsafe extern "system" fn gusset_veh_handler(info: *mut ExceptionPointers) -> Long {
    if !info.is_null() {
        // SAFETY: `info` is supplied by the Windows exception dispatcher and
        // checked non-null above.
        let rec = unsafe { (*info).exception_record };
        if !rec.is_null() {
            // SAFETY: `rec` is non-null and points to a valid `EXCEPTION_RECORD`.
            let code = unsafe { (*rec).exception_code };
            if code == STATUS_STACK_OVERFLOW {
                return EXCEPTION_CONTINUE_SEARCH;
            }
        }
    }
    EXCEPTION_CONTINUE_SEARCH
}

/// Process-wide VEH registration handle (stored as `usize` for `Send + Sync`).
static VEH_HANDLE: OnceLock<usize> = OnceLock::new();

fn ensure_veh_installed() -> bool {
    if cfg!(miri) {
        return true;
    }
    let handle = *VEH_HANDLE.get_or_init(|| {
        // SAFETY: `gusset_veh_handler` has the required `extern "system"` ABI
        // and never panics or allocates. `first = 0` appends after Go's runtime
        // VEH so Go's own exception handling runs first.
        unsafe { AddVectoredExceptionHandler(0, gusset_veh_handler) as usize }
    });
    handle != 0
}

/// Windows has no `SIGPIPE`; writes to a closed pipe return `ERROR_BROKEN_PIPE`
/// or `ERROR_NO_DATA` without raising a signal.
pub fn block_sigpipe_on_this_thread() -> bool {
    true
}

/// RAII guard for per-worker stack exception protection on Windows (I5/R8).
pub struct SigAltStackGuard {
    _guarantee_bytes: Ulong,
}

/// Reports the calling OS thread's reserved stack size via
/// `GetCurrentThreadStackLimits` (I5/R8).
pub fn current_thread_stack_size() -> Option<usize> {
    if cfg!(miri) {
        return None;
    }
    let mut low: UlongPtr = 0;
    let mut high: UlongPtr = 0;
    // SAFETY: `low` and `high` are valid writable stack locals.
    unsafe {
        GetCurrentThreadStackLimits(&mut low, &mut high);
    }
    high.checked_sub(low).filter(|&size| size > 0)
}

/// Size of the worker thread stack guarantee on Windows (64 KiB).
pub fn sigaltstack_size() -> usize {
    SIGALTSTACK_MIN
}

/// Returns the system page size via `GetSystemInfo`, or 4096 as a fallback.
pub(crate) fn page_size() -> usize {
    if cfg!(miri) {
        return 4096;
    }
    // SAFETY: `SystemInfo` is a plain C struct initialized to zero before
    // `GetSystemInfo` populates it.
    let mut info: SystemInfo = unsafe { std::mem::zeroed() };
    // SAFETY: `&mut info` is valid and writable.
    unsafe {
        GetSystemInfo(&mut info);
    }
    if info.dw_page_size > 0 {
        info.dw_page_size as usize
    } else {
        4096
    }
}

/// Installs Windows worker stack protection: ensures the process-wide Vectored
/// Exception Handler is registered and reserves a 64 KiB guard-page margin on
/// the current thread via `SetThreadStackGuarantee` (I5/R8).
pub fn install_sigaltstack() -> Option<SigAltStackGuard> {
    if cfg!(miri) {
        return Some(SigAltStackGuard {
            _guarantee_bytes: 0,
        });
    }
    if !ensure_veh_installed() {
        return None;
    }
    let mut guarantee: Ulong = sigaltstack_size() as Ulong;
    // SAFETY: `guarantee` is a valid writable `ULONG` out/in pointer.
    let ok = unsafe { SetThreadStackGuarantee(&mut guarantee) };
    if ok == 0 {
        return None;
    }
    Some(SigAltStackGuard {
        _guarantee_bytes: guarantee,
    })
}

/// One non-blocking attempt to write a whole completion record to a Windows
/// named pipe (`PIPE_NOWAIT`).
pub fn write_record_attempt(handle: WakeHandle, bytes: &[u8]) -> Result<()> {
    if !is_valid_wake_handle(handle) {
        return Err(Error::new(ErrorKind::InvalidInput, "invalid wake handle"));
    }

    let raw = handle as WinHandle;
    let mut remaining = bytes;
    let mut committed = false;
    let mut stalled_since: Option<std::time::Instant> = None;
    let mut backoff = std::time::Duration::ZERO;

    while !remaining.is_empty() {
        let chunk_len = Dword::try_from(remaining.len()).unwrap_or(Dword::MAX);
        let mut written: Dword = 0;
        // SAFETY: `remaining` is a valid readable slice of at least `chunk_len`
        // bytes, `written` is a valid writable `DWORD`, and `raw` was validated
        // as a non-null handle.
        let ok = unsafe {
            WriteFile(
                raw,
                remaining.as_ptr().cast(),
                chunk_len,
                &mut written,
                ptr::null_mut(),
            )
        };

        if ok == 0 {
            let err = Error::last_os_error();
            match err.raw_os_error() {
                Some(ERROR_PIPE_BUSY | ERROR_IO_PENDING) => {
                    if !committed {
                        return Err(Error::new(ErrorKind::WouldBlock, "completion pipe full"));
                    }
                    let stalled_since = *stalled_since.get_or_insert_with(std::time::Instant::now);
                    if stalled_since.elapsed() >= TORN_WRITE_DEADLINE {
                        return Err(Error::new(
                            ErrorKind::TimedOut,
                            "torn completion write; pipe stayed full after a short write",
                        ));
                    }
                    if backoff.is_zero() {
                        std::thread::yield_now();
                        backoff = std::time::Duration::from_micros(50);
                    } else {
                        std::thread::sleep(backoff);
                        backoff = (backoff * 2).min(WRITE_TICKET_MAX_BACKOFF);
                    }
                    continue;
                }
                _ => return Err(err),
            }
        } else if written == 0 {
            // On Windows, `WriteFile` on a `PIPE_NOWAIT` named pipe returns
            // TRUE with `written == 0` when the pipe buffer is full.
            if !committed {
                return Err(Error::new(ErrorKind::WouldBlock, "completion pipe full"));
            }
            let stalled_since = *stalled_since.get_or_insert_with(std::time::Instant::now);
            if stalled_since.elapsed() >= TORN_WRITE_DEADLINE {
                return Err(Error::new(
                    ErrorKind::TimedOut,
                    "torn completion write; pipe stayed full after a short write",
                ));
            }
            if backoff.is_zero() {
                std::thread::yield_now();
                backoff = std::time::Duration::from_micros(50);
            } else {
                std::thread::sleep(backoff);
                backoff = (backoff * 2).min(WRITE_TICKET_MAX_BACKOFF);
            }
        } else {
            committed = true;
            stalled_since = None;
            backoff = std::time::Duration::ZERO;
            remaining = &remaining[written as usize..];
        }
    }

    Ok(())
}

/// Windows named pipes size their buffers at `CreateNamedPipeW` creation time.
pub fn ensure_pipe_capacity(_handle: WakeHandle, _bytes: usize) -> std::result::Result<(), String> {
    Ok(())
}

/// Checks that `handle` is an open Win32 pipe `HANDLE` without mutating it.
pub fn check_pipe_write_end(handle: WakeHandle) -> Result<()> {
    if !is_valid_wake_handle(handle) {
        return Err(Error::new(ErrorKind::InvalidInput, "invalid wake handle"));
    }
    let raw = handle as WinHandle;
    let mut flags: Dword = 0;
    // SAFETY: `GetHandleInformation` only queries handle validity/flags.
    if unsafe { GetHandleInformation(raw, &mut flags) } == 0 {
        return Err(Error::last_os_error());
    }
    // SAFETY: `GetFileType` only queries the kernel object type of `raw`.
    if unsafe { GetFileType(raw) } != FILE_TYPE_PIPE {
        return Err(Error::new(ErrorKind::InvalidInput, "handle is not a pipe"));
    }
    Ok(())
}

/// Switches a Windows named pipe `HANDLE` to non-blocking (`PIPE_NOWAIT`) mode.
pub fn set_nonblocking(handle: WakeHandle) -> Result<()> {
    if !is_valid_wake_handle(handle) {
        return Err(Error::new(ErrorKind::InvalidInput, "invalid wake handle"));
    }
    let mode: Dword = PIPE_NOWAIT;
    // SAFETY: `raw` is a validated pipe handle and `&mode` points to a valid
    // `DWORD`; null collection count and timeout pointers leave them unchanged.
    if unsafe { SetNamedPipeHandleState(handle as WinHandle, &mode, ptr::null(), ptr::null()) } == 0
    {
        return Err(Error::last_os_error());
    }
    Ok(())
}

/// Closes a Win32 `HANDLE` once.
pub fn close_fd(handle: WakeHandle) {
    close_fd_with(handle, |h| {
        // SAFETY: closing a handle exclusively owned by the caller.
        unsafe { CloseHandle(h as WinHandle) }
    });
}

/// [`close_fd`] with the close callback supplied for testing.
pub(crate) fn close_fd_with(handle: WakeHandle, close: impl FnOnce(WakeHandle) -> i32) {
    if is_valid_wake_handle(handle) {
        close(handle);
    }
}
