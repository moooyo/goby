use std::ffi::{c_int, c_void};
use std::fs::File;
use std::io::{self, ErrorKind, Write};
use std::os::unix::io::AsRawFd;
use std::ptr;
use std::sync::Arc;

const PROT_READ: c_int = 0x1;
const PROT_WRITE: c_int = 0x2;
const MAP_SHARED: c_int = 0x1;
const MAP_FAILED: *mut c_void = !0usize as *mut c_void;

extern "C" {
    fn mmap(
        addr: *mut c_void,
        len: usize,
        prot: c_int,
        flags: c_int,
        fd: c_int,
        offset: i64,
    ) -> *mut c_void;
    fn munmap(addr: *mut c_void, len: usize) -> c_int;
}

/// Long-lived shared memory mapping (`memfd` on Linux, unlinked temp file on
/// macOS/other Unix) negotiated once during `Hello`/`Ready` for zero-pipe
/// small stateless CPU job I/O (`resize_image`, `subset_font`, `probe`).
pub struct SlabMapping {
    ptr: *mut u8,
    len: usize,
}

// SAFETY: Disjoint (offset, len) byte ranges within the shared slab are owned
// exclusively by at most one in-flight job at a time (coordinated by the Go
// host's per-helper slab slot allocator and ordered via control-socket syscalls).
unsafe impl Send for SlabMapping {}
unsafe impl Sync for SlabMapping {}

impl SlabMapping {
    /// Maps the first `len` bytes of `file` as `PROT_READ | PROT_WRITE, MAP_SHARED`.
    pub fn from_file(file: &File, len: usize) -> io::Result<Arc<Self>> {
        if len == 0 {
            return Err(io::Error::new(
                ErrorKind::InvalidInput,
                "slab length must be non-zero",
            ));
        }
        let meta = file.metadata()?;
        if (meta.len() as usize) < len {
            return Err(io::Error::new(
                ErrorKind::InvalidInput,
                format!(
                    "slab file length {} smaller than declared {}",
                    meta.len(),
                    len
                ),
            ));
        }
        let raw = unsafe {
            mmap(
                ptr::null_mut(),
                len,
                PROT_READ | PROT_WRITE,
                MAP_SHARED,
                file.as_raw_fd(),
                0,
            )
        };
        if raw == MAP_FAILED || raw.is_null() {
            return Err(io::Error::last_os_error());
        }
        Ok(Arc::new(Self {
            ptr: raw.cast::<u8>(),
            len,
        }))
    }

    pub fn len(&self) -> usize {
        self.len
    }

    pub fn is_empty(&self) -> bool {
        self.len == 0
    }

    /// Creates a bounds-checked read-only view into `[offset, offset + len)`.
    pub fn slice(self: &Arc<Self>, offset: usize, len: usize) -> Result<SlabSlice, String> {
        let end = offset
            .checked_add(len)
            .ok_or_else(|| "slab input range overflow".to_string())?;
        if end > self.len {
            return Err(format!(
                "slab input range [{}..{}] exceeds slab length {}",
                offset, end, self.len
            ));
        }
        Ok(SlabSlice {
            mapping: Arc::clone(self),
            offset,
            len,
        })
    }

    /// Creates a bounds-checked writer targeting `[offset, offset + cap)`.
    pub fn writer(self: &Arc<Self>, offset: usize, cap: usize) -> Result<SlabOutputWriter, String> {
        if cap == 0 {
            return Err("slab output capacity must be non-zero".to_string());
        }
        let end = offset
            .checked_add(cap)
            .ok_or_else(|| "slab output range overflow".to_string())?;
        if end > self.len {
            return Err(format!(
                "slab output range [{}..{}] exceeds slab length {}",
                offset, end, self.len
            ));
        }
        Ok(SlabOutputWriter {
            mapping: Arc::clone(self),
            offset,
            cap,
            written: 0,
            overflowed: false,
        })
    }
}

impl Drop for SlabMapping {
    fn drop(&mut self) {
        if !self.ptr.is_null() && self.len > 0 {
            unsafe {
                let _ = munmap(self.ptr.cast::<c_void>(), self.len);
            }
            self.ptr = ptr::null_mut();
            self.len = 0;
        }
    }
}

/// Bounds-checked read-only byte range inside a resident `SlabMapping`.
#[derive(Clone)]
pub struct SlabSlice {
    mapping: Arc<SlabMapping>,
    offset: usize,
    len: usize,
}

impl SlabSlice {
    pub fn as_slice(&self) -> &[u8] {
        if self.len == 0 {
            &[]
        } else {
            unsafe { std::slice::from_raw_parts(self.mapping.ptr.add(self.offset), self.len) }
        }
    }

    pub fn len(&self) -> usize {
        self.len
    }

    pub fn is_empty(&self) -> bool {
        self.len == 0
    }
}

/// Bounds-checked `io::Write` sink writing directly into a slot's output region
/// inside a resident `SlabMapping`.
pub struct SlabOutputWriter {
    mapping: Arc<SlabMapping>,
    offset: usize,
    cap: usize,
    written: usize,
    overflowed: bool,
}

impl SlabOutputWriter {
    pub fn offset(&self) -> usize {
        self.offset
    }

    pub fn written(&self) -> usize {
        self.written
    }

    pub fn overflowed(&self) -> bool {
        self.overflowed
    }
}

impl Write for SlabOutputWriter {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        if buf.is_empty() {
            return Ok(0);
        }
        let next = self
            .written
            .checked_add(buf.len())
            .ok_or_else(|| io::Error::new(ErrorKind::WriteZero, "slab_overflow"))?;
        if next > self.cap {
            self.overflowed = true;
            return Err(io::Error::new(ErrorKind::WriteZero, "slab_overflow"));
        }
        unsafe {
            ptr::copy_nonoverlapping(
                buf.as_ptr(),
                self.mapping.ptr.add(self.offset + self.written),
                buf.len(),
            );
        }
        self.written = next;
        Ok(buf.len())
    }

    fn flush(&mut self) -> io::Result<()> {
        Ok(())
    }
}

/// Input byte source for a worker job: either an attached `SCM_RIGHTS` file/pipe
/// descriptor or a zero-copy slice inside the resident shared `memfd` slab.
pub enum JobInput {
    File(File),
    Slab(SlabSlice),
}

impl JobInput {
    pub fn into_file(self) -> Option<File> {
        match self {
            JobInput::File(f) => Some(f),
            JobInput::Slab(_) => None,
        }
    }
}

/// Output byte sink for a worker job: either an attached `SCM_RIGHTS` pipe/file
/// descriptor or a direct writer into the resident shared `memfd` slab.
pub enum JobOutput {
    File(File),
    Slab(SlabOutputWriter),
}

impl JobOutput {
    pub fn into_file(self) -> Option<File> {
        match self {
            JobOutput::File(f) => Some(f),
            JobOutput::Slab(_) => None,
        }
    }

    pub fn is_slab(&self) -> bool {
        matches!(self, JobOutput::Slab(_))
    }

    pub fn slab_result(&self) -> Option<(usize, usize, bool)> {
        match self {
            JobOutput::Slab(w) => Some((w.offset(), w.written(), w.overflowed())),
            JobOutput::File(_) => None,
        }
    }
}

impl Write for JobOutput {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        match self {
            JobOutput::File(f) => f.write(buf),
            JobOutput::Slab(w) => w.write(buf),
        }
    }

    fn flush(&mut self) -> io::Result<()> {
        match self {
            JobOutput::File(f) => f.flush(),
            JobOutput::Slab(w) => w.flush(),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::fs::OpenOptions;

    #[test]
    fn slab_mapping_round_trip_and_overflow_guard() {
        let path = std::env::temp_dir().join(format!(
            "goby-slab-unit-{}-{}.bin",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        let file = OpenOptions::new()
            .read(true)
            .write(true)
            .create_new(true)
            .open(&path)
            .expect("create temp slab file");
        let _ = std::fs::remove_file(&path);
        file.set_len(4096).expect("truncate slab");

        let slab = SlabMapping::from_file(&file, 4096).expect("mmap slab");
        let mut w = slab.writer(1024, 16).expect("writer");
        w.write_all(b"hello slab").expect("write within cap");
        assert_eq!(w.written(), 10);
        assert!(!w.overflowed());

        let r = slab.slice(1024, 10).expect("slice");
        assert_eq!(r.as_slice(), b"hello slab");

        let err = w.write_all(b"0123456789").unwrap_err();
        assert_eq!(err.kind(), ErrorKind::WriteZero);
        assert!(w.overflowed());
        assert_eq!(w.written(), 10);

        assert!(slab.slice(4090, 16).is_err());
        assert!(slab.writer(4090, 16).is_err());
    }
}
