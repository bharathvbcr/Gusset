//! Helpers shared by every Rust test binary in this workspace.
//!
//! Each integration test is its own crate, so a private helper cannot be
//! shared and each file grew its own copy: eight `make_pipe`s, four ticket
//! readers in three shapes, three `Must` traits and three repo-file readers.
//! A fix to one copy (a bounded wait, close-on-exec) silently missed the
//! rest. This is the one definition. It is a directory, so Cargo never builds
//! it as a test binary of its own, and every binary still runs in its own
//! process.
//!
//! The workspace-root `tests/` files reach it as `mod common;`. The others
//! name it with `#[path]`: `crates/gusset/tests/*.rs`,
//! `crates/gusset-example/tests/*.rs`, and the pool unit tests in
//! `crates/gusset/src/pool/tests/mod.rs`. A binary uses only some of these
//! helpers, hence `dead_code`. The lib's `deny(unsafe_code)` reaches the copy
//! the unit tests compile, hence `unsafe_code`. `procfs` holds the
//! `/proc/self` readers and the idle-thread baseline the resource-hygiene tests
//! share; it exists on Linux only.

#![allow(dead_code, unsafe_code)]

#[cfg(target_os = "linux")]
pub mod procfs;

use std::path::PathBuf;
use std::time::{Duration, Instant};

/// How long [`read_ticket`] waits for a completion before failing the test.
///
/// A regression that loses a ticket then fails with a message instead of
/// hanging the binary until CI's job timeout.
pub const TICKET_WAIT: Duration = Duration::from_secs(5);

/// `expect` without tripping the crate's R3 clippy ban on it.
pub trait Must<T> {
    /// The value, or a panic naming `msg` and the failure.
    fn must(self, msg: &str) -> T;
}

impl<T, E: std::fmt::Debug> Must<T> for Result<T, E> {
    fn must(self, msg: &str) -> T {
        match self {
            Ok(v) => v,
            Err(e) => panic!("{msg}: {e:?}"),
        }
    }
}

impl<T> Must<T> for Option<T> {
    fn must(self, msg: &str) -> T {
        match self {
            Some(v) => v,
            None => panic!("{msg}: None"),
        }
    }
}

/// Platform pipe handle type matching `gusset::pool::sys::WakeHandle`.
#[cfg(unix)]
pub type PipeHandle = i32;

/// Platform pipe handle type matching `gusset::pool::sys::WakeHandle`.
#[cfg(windows)]
pub type PipeHandle = usize;

/// Closes a pipe handle created by [`make_pipe`].
#[cfg(unix)]
pub fn close_pipe_end(fd: PipeHandle) {
    // SAFETY: closing a descriptor owned by the test.
    unsafe {
        libc::close(fd);
    }
}

/// Closes a pipe handle created by [`make_pipe`].
#[cfg(windows)]
pub fn close_pipe_end(handle: PipeHandle) {
    if handle != 0 && handle != usize::MAX {
        // SAFETY: closing a handle owned by the test.
        unsafe {
            win_pipe::CloseHandle(handle as *mut libc::c_void);
        }
    }
}

#[cfg(windows)]
mod win_pipe {
    use std::sync::atomic::{AtomicU64, Ordering};

    pub type WinHandle = *mut libc::c_void;
    pub const INVALID_HANDLE_VALUE: WinHandle = (-1isize) as WinHandle;
    pub const PIPE_ACCESS_INBOUND: u32 = 0x0000_0001;
    pub const FILE_FLAG_FIRST_PIPE_INSTANCE: u32 = 0x0008_0000;
    pub const PIPE_TYPE_BYTE: u32 = 0x0000_0000;
    pub const PIPE_READMODE_BYTE: u32 = 0x0000_0000;
    pub const PIPE_WAIT: u32 = 0x0000_0000;
    pub const GENERIC_WRITE: u32 = 0x4000_0000;
    pub const OPEN_EXISTING: u32 = 3;
    pub const FILE_ATTRIBUTE_NORMAL: u32 = 0x0000_0080;
    pub const ERROR_BROKEN_PIPE: i32 = 109;
    pub const ERROR_PIPE_NOT_CONNECTED: i32 = 233;

    #[link(name = "kernel32")]
    unsafe extern "system" {
        pub fn CreateNamedPipeW(
            lp_name: *const u16,
            dw_open_mode: u32,
            dw_pipe_mode: u32,
            n_max_instances: u32,
            n_out_buffer_size: u32,
            n_in_buffer_size: u32,
            n_default_time_out: u32,
            lp_security_attributes: *mut libc::c_void,
        ) -> WinHandle;
        pub fn CreateFileW(
            lp_file_name: *const u16,
            dw_desired_access: u32,
            dw_share_mode: u32,
            lp_security_attributes: *mut libc::c_void,
            dw_creation_disposition: u32,
            dw_flags_and_attributes: u32,
            h_template_file: WinHandle,
        ) -> WinHandle;
        pub fn PeekNamedPipe(
            h_named_pipe: WinHandle,
            lp_buffer: *mut libc::c_void,
            n_buffer_size: u32,
            lp_bytes_read: *mut u32,
            lp_total_bytes_avail: *mut u32,
            lp_bytes_left_this_message: *mut u32,
        ) -> i32;
        pub fn ReadFile(
            h_file: WinHandle,
            lp_buffer: *mut libc::c_void,
            n_number_of_bytes_to_read: u32,
            lp_number_of_bytes_read: *mut u32,
            lp_overlapped: *mut libc::c_void,
        ) -> i32;
        pub fn WriteFile(
            h_file: WinHandle,
            lp_buffer: *const libc::c_void,
            n_number_of_bytes_to_write: u32,
            lp_number_of_bytes_written: *mut u32,
            lp_overlapped: *mut libc::c_void,
        ) -> i32;
        pub fn CloseHandle(h_object: WinHandle) -> i32;
    }

    static NEXT_PIPE_ID: AtomicU64 = AtomicU64::new(1);

    pub fn unique_pipe_name() -> Vec<u16> {
        let id = NEXT_PIPE_ID.fetch_add(1, Ordering::Relaxed);
        let name = format!("\\\\.\\pipe\\gusset-test-{}-{}", std::process::id(), id);
        name.encode_utf16().chain(std::iter::once(0)).collect()
    }
}

/// A pipe for completion tickets, as `(read_handle, write_handle)`.
///
/// The write end is handed to `Handle::open`, which takes ownership of it and
/// closes it in `close()`. The read end stays with the caller, which must close
/// it itself.
#[cfg(unix)]
pub fn make_pipe() -> (PipeHandle, PipeHandle) {
    let mut fds = [0i32; 2];
    // SAFETY: `fds` is a valid two-element array for pipe(2) to fill.
    let rc = unsafe { libc::pipe(fds.as_mut_ptr()) };
    assert_eq!(rc, 0, "pipe() failed");
    (fds[0], fds[1])
}

/// A Windows named pipe pair for completion tickets, as `(read_handle, write_handle)`.
#[cfg(windows)]
pub fn make_pipe() -> (PipeHandle, PipeHandle) {
    use win_pipe::*;
    let name = unique_pipe_name();
    // SAFETY: `name` is NUL-terminated UTF-16.
    let server = unsafe {
        CreateNamedPipeW(
            name.as_ptr(),
            PIPE_ACCESS_INBOUND | FILE_FLAG_FIRST_PIPE_INSTANCE,
            PIPE_TYPE_BYTE | PIPE_READMODE_BYTE | PIPE_WAIT,
            1,
            64 * 1024,
            64 * 1024,
            0,
            std::ptr::null_mut(),
        )
    };
    assert_ne!(
        server,
        INVALID_HANDLE_VALUE,
        "CreateNamedPipeW failed: {}",
        std::io::Error::last_os_error()
    );
    // SAFETY: `name` is NUL-terminated UTF-16; connects client write end to server.
    let client = unsafe {
        CreateFileW(
            name.as_ptr(),
            GENERIC_WRITE,
            0,
            std::ptr::null_mut(),
            OPEN_EXISTING,
            FILE_ATTRIBUTE_NORMAL,
            std::ptr::null_mut(),
        )
    };
    if client == INVALID_HANDLE_VALUE {
        let err = std::io::Error::last_os_error();
        // SAFETY: `server` is a valid handle created above.
        unsafe {
            CloseHandle(server);
        }
        panic!("CreateFileW failed: {err}");
    }
    (server as usize, client as usize)
}

/// True when `write_fd` is open *and still refers to the same pipe as
/// `read_fd`*.
#[cfg(unix)]
pub fn still_the_same_pipe(write_fd: PipeHandle, read_fd: PipeHandle) -> bool {
    let out: [u8; 1] = [0xA5];
    // SAFETY: writing one byte from a valid stack buffer to a candidate fd.
    let n = unsafe { libc::write(write_fd, out.as_ptr() as *const libc::c_void, 1) };
    if n != 1 {
        return false;
    }
    let mut back = [0u8; 1];
    // SAFETY: reading one byte into a valid stack buffer.
    let n = unsafe { libc::read(read_fd, back.as_mut_ptr() as *mut libc::c_void, 1) };
    n == 1 && back[0] == 0xA5
}

/// True when `write_handle` is open and still connected to `read_handle`.
#[cfg(windows)]
pub fn still_the_same_pipe(write_handle: PipeHandle, read_handle: PipeHandle) -> bool {
    use win_pipe::*;
    let out: [u8; 1] = [0xA5];
    let mut written: u32 = 0;
    // SAFETY: valid 1-byte buffer and handle.
    let ok = unsafe {
        WriteFile(
            write_handle as WinHandle,
            out.as_ptr().cast(),
            1,
            &mut written,
            std::ptr::null_mut(),
        )
    };
    if ok == 0 || written != 1 {
        return false;
    }
    let mut back = [0u8; 1];
    let mut read: u32 = 0;
    // SAFETY: valid 1-byte buffer and handle.
    let ok = unsafe {
        ReadFile(
            read_handle as WinHandle,
            back.as_mut_ptr().cast(),
            1,
            &mut read,
            std::ptr::null_mut(),
        )
    };
    ok != 0 && read == 1 && back[0] == 0xA5
}

/// True when every write end of the pipe behind `read_fd` is closed, which a
/// read reports as end of file once the unread bytes are drained.
#[cfg(unix)]
pub fn write_end_released(read_fd: PipeHandle) -> bool {
    // SAFETY: F_GETFL/F_SETFL on a descriptor the caller owns.
    let flags = unsafe { libc::fcntl(read_fd, libc::F_GETFL) };
    assert!(flags != -1, "F_GETFL on the read end failed");
    // SAFETY: as above; only O_NONBLOCK is added.
    let rc = unsafe { libc::fcntl(read_fd, libc::F_SETFL, flags | libc::O_NONBLOCK) };
    assert!(rc != -1, "F_SETFL O_NONBLOCK on the read end failed");
    let mut buf = [0u8; 256];
    loop {
        // SAFETY: reading into a valid stack buffer of the length passed.
        let n = unsafe { libc::read(read_fd, buf.as_mut_ptr() as *mut libc::c_void, buf.len()) };
        if n == 0 {
            return true;
        }
        if n > 0 {
            continue;
        }
        match std::io::Error::last_os_error().raw_os_error() {
            Some(libc::EINTR) => continue,
            Some(e) if e == libc::EAGAIN || e == libc::EWOULDBLOCK => return false,
            other => panic!("read on the pipe's read end failed: {other:?}"),
        }
    }
}

/// True when the write end of the Windows named pipe behind `read_handle` is closed.
#[cfg(windows)]
pub fn write_end_released(read_handle: PipeHandle) -> bool {
    use win_pipe::*;
    let mut buf = [0u8; 256];
    loop {
        let mut avail: u32 = 0;
        // SAFETY: `read_handle` is a valid pipe handle owned by the test.
        let ok = unsafe {
            PeekNamedPipe(
                read_handle as WinHandle,
                std::ptr::null_mut(),
                0,
                std::ptr::null_mut(),
                &mut avail,
                std::ptr::null_mut(),
            )
        };
        if ok == 0 {
            match std::io::Error::last_os_error().raw_os_error() {
                Some(ERROR_BROKEN_PIPE | ERROR_PIPE_NOT_CONNECTED) => return true,
                other => panic!("PeekNamedPipe on read end failed: {other:?}"),
            }
        }
        if avail == 0 {
            return false;
        }
        let to_read = (avail as usize).min(buf.len()) as u32;
        let mut read: u32 = 0;
        // SAFETY: `buf` is valid for `to_read` bytes.
        let ok = unsafe {
            ReadFile(
                read_handle as WinHandle,
                buf.as_mut_ptr().cast(),
                to_read,
                &mut read,
                std::ptr::null_mut(),
            )
        };
        if ok == 0 {
            return true;
        }
    }
}

/// Reads one completion ticket, failing the test if none arrives within
/// [`TICKET_WAIT`] or the pipe closes first.
pub fn read_ticket(fd: PipeHandle) -> u64 {
    match read_ticket_within(fd, TICKET_WAIT) {
        Some(t) => t,
        None => panic!("no completion ticket within {TICKET_WAIT:?}, or the pipe closed"),
    }
}

/// Reads one 8-byte completion ticket, or `None` once `limit` passes without
/// one or the pipe reports end-of-file or an error.
#[cfg(unix)]
pub fn read_ticket_within(fd: PipeHandle, limit: Duration) -> Option<u64> {
    let deadline = Instant::now() + limit;
    let mut buf = [0u8; 8];
    let mut got = 0usize;
    while got < buf.len() {
        let left = deadline.saturating_duration_since(Instant::now());
        if left.is_zero() {
            return None;
        }
        let mut pfd = libc::pollfd {
            fd,
            events: libc::POLLIN,
            revents: 0,
        };
        let ms = left.as_millis().min(i32::MAX as u128) as i32;
        // SAFETY: `pfd` is one valid pollfd for the duration of the call.
        let rc = unsafe { libc::poll(&mut pfd, 1, ms.max(1)) };
        if rc <= 0 {
            continue;
        }
        // SAFETY: reading into a valid stack buffer from the pipe's read end.
        let n = unsafe {
            libc::read(
                fd,
                buf.as_mut_ptr().add(got) as *mut libc::c_void,
                buf.len() - got,
            )
        };
        if n <= 0 {
            return None;
        }
        got += n as usize;
    }
    Some(u64::from_ne_bytes(buf))
}

/// True when the pipe read end has at least 1 byte ready within `limit`.
#[cfg(unix)]
pub fn completion_ready_within(fd: PipeHandle, ms: i32) -> bool {
    let mut pfd = libc::pollfd {
        fd,
        events: libc::POLLIN,
        revents: 0,
    };
    // SAFETY: one valid pollfd on the stack.
    let n = unsafe { libc::poll(&mut pfd, 1, ms) };
    n == 1 && pfd.revents & libc::POLLIN != 0
}

/// True when the Windows named pipe read end has at least 1 byte ready within `ms`.
#[cfg(windows)]
pub fn completion_ready_within(handle: PipeHandle, ms: i32) -> bool {
    use win_pipe::*;
    let deadline = Instant::now() + Duration::from_millis(ms.max(0) as u64);
    loop {
        let mut avail: u32 = 0;
        // SAFETY: `handle` is a valid pipe handle owned by the test.
        let ok = unsafe {
            PeekNamedPipe(
                handle as WinHandle,
                std::ptr::null_mut(),
                0,
                std::ptr::null_mut(),
                &mut avail,
                std::ptr::null_mut(),
            )
        };
        if ok == 0 {
            return false;
        }
        if avail > 0 {
            return true;
        }
        if Instant::now() >= deadline {
            return false;
        }
        std::thread::sleep(Duration::from_millis(1));
    }
}

/// Reads exactly `n` bytes from the completion pipe within `limit`, or `None`.
#[cfg(unix)]
pub fn read_exact_within(fd: PipeHandle, n: usize, limit: Duration) -> Option<Vec<u8>> {
    let deadline = Instant::now() + limit;
    let mut out = vec![0u8; n];
    let mut got = 0usize;
    while got < n {
        let left = deadline.saturating_duration_since(Instant::now());
        if left.is_zero() {
            return None;
        }
        let mut pfd = libc::pollfd {
            fd,
            events: libc::POLLIN,
            revents: 0,
        };
        let ms = left.as_millis().min(i32::MAX as u128) as i32;
        // SAFETY: `pfd` is one valid pollfd for the duration of the call.
        let rc = unsafe { libc::poll(&mut pfd, 1, ms.max(1)) };
        if rc <= 0 {
            continue;
        }
        // SAFETY: reading into a valid buffer from the pipe's read end.
        let r = unsafe { libc::read(fd, out[got..].as_mut_ptr().cast(), n - got) };
        if r <= 0 {
            return None;
        }
        got += r as usize;
    }
    Some(out)
}

/// Reads exactly `n` bytes from a Windows named pipe within `limit`, or `None`.
#[cfg(windows)]
pub fn read_exact_within(handle: PipeHandle, n: usize, limit: Duration) -> Option<Vec<u8>> {
    use win_pipe::*;
    let deadline = Instant::now() + limit;
    let mut out = vec![0u8; n];
    let mut got = 0usize;
    while got < n {
        let mut avail: u32 = 0;
        // SAFETY: `handle` is a valid pipe handle owned by the test.
        let ok = unsafe {
            PeekNamedPipe(
                handle as WinHandle,
                std::ptr::null_mut(),
                0,
                std::ptr::null_mut(),
                &mut avail,
                std::ptr::null_mut(),
            )
        };
        if ok == 0 {
            return None;
        }
        if avail == 0 {
            if Instant::now() >= deadline {
                return None;
            }
            std::thread::sleep(Duration::from_millis(1));
            continue;
        }
        let want = ((n - got) as u32).min(avail);
        let mut read: u32 = 0;
        // SAFETY: `out[got..got+want]` is within `out`.
        let ok = unsafe {
            ReadFile(
                handle as WinHandle,
                out[got..].as_mut_ptr().cast(),
                want,
                &mut read,
                std::ptr::null_mut(),
            )
        };
        if ok == 0 || read == 0 {
            return None;
        }
        got += read as usize;
    }
    Some(out)
}

/// Reads one 8-byte completion ticket from a Windows named pipe within `limit`.
#[cfg(windows)]
pub fn read_ticket_within(handle: PipeHandle, limit: Duration) -> Option<u64> {
    let bytes = read_exact_within(handle, 8, limit)?;
    let mut buf = [0u8; 8];
    buf.copy_from_slice(&bytes);
    Some(u64::from_ne_bytes(buf))
}

/// The workspace root.
///
/// Every binary that includes this module is a `[[test]]` of a crate two
/// levels down (`crates/<name>`), wherever its source file lives, so
/// `CARGO_MANIFEST_DIR` is that crate.
pub fn repo_root() -> PathBuf {
    PathBuf::from(env!("CARGO_MANIFEST_DIR")).join("../..")
}

/// Reads a file named relative to the workspace root, failing the test with
/// the full path if it cannot.
pub fn read_repo_file(rel: &str) -> String {
    let full = repo_root().join(rel);
    match std::fs::read_to_string(&full) {
        Ok(s) => s,
        Err(e) => panic!("cannot read {}: {}", full.display(), e),
    }
}
