use std::cell::RefCell;
use std::ffi::{c_char, c_int, c_void, CStr, CString};
use std::fs::File;
use std::io::{self, Read, Write};
use std::os::unix::fs::FileExt;
use std::ptr;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::Arc;

pub use goby_helper_wire::CancelState;
use goby_helper_wire::{JobResult, JobStartPayload};

#[allow(
    non_upper_case_globals,
    non_camel_case_types,
    non_snake_case,
    dead_code,
    clippy::all
)]
pub mod ffi {
    include!(concat!(env!("OUT_DIR"), "/libav_bindings.rs"));
}

pub const AVIO_BUF_SIZE: usize = 262144;

pub fn set_log_level_warning() {
    unsafe {
        ffi::av_log_set_level(ffi::AV_LOG_WARNING as c_int);
    }
}

pub fn av_err_eagain() -> c_int {
    unsafe { ffi::goby_averror_eagain() }
}

pub fn av_err_enomem() -> c_int {
    unsafe { ffi::goby_averror_enomem() }
}

pub fn av_err_epipe() -> c_int {
    unsafe { ffi::goby_averror_epipe() }
}

pub fn av_err_eof() -> c_int {
    unsafe { ffi::goby_averror_eof() }
}

pub fn av_err_exit() -> c_int {
    unsafe { ffi::goby_averror_exit() }
}

pub fn av_err_unknown() -> c_int {
    unsafe { ffi::goby_averror_unknown() }
}

pub fn av_nopts() -> i64 {
    unsafe { ffi::goby_av_nopts_value() }
}

pub fn mktag_hvc1() -> u32 {
    unsafe { ffi::goby_mktag_hvc1() }
}

pub fn rational(num: i32, den: i32) -> ffi::AVRational {
    ffi::AVRational { num, den }
}

pub fn av_inv_q(q: ffi::AVRational) -> ffi::AVRational {
    ffi::AVRational {
        num: q.den,
        den: q.num,
    }
}

pub fn av_err_string(errnum: c_int) -> String {
    let mut buf = [0u8; 128];
    let rc = unsafe {
        ffi::av_strerror(errnum, buf.as_mut_ptr() as *mut c_char, buf.len())
    };
    if rc < 0 {
        return format!("libav error {}", errnum);
    }
    let nul = buf.iter().position(|&b| b == 0).unwrap_or(buf.len());
    String::from_utf8_lossy(&buf[..nul]).into_owned()
}

pub fn libav_version_string() -> String {
    let mut buf = [0u8; 128];
    unsafe {
        ffi::goby_libav_version_string(buf.as_mut_ptr() as *mut c_char, buf.len());
    }
    let nul = buf.iter().position(|&b| b == 0).unwrap_or(buf.len());
    String::from_utf8_lossy(&buf[..nul]).into_owned()
}

pub fn to_cstring(s: &str) -> Option<CString> {
    CString::new(s).ok()
}

pub fn pix_fmt_name(fmt: ffi::AVPixelFormat) -> Option<String> {
    let ptr = unsafe { ffi::av_get_pix_fmt_name(fmt) };
    if ptr.is_null() {
        return None;
    }
    Some(unsafe { CStr::from_ptr(ptr) }.to_string_lossy().into_owned())
}

// ---------------------------------------------------------------------------
// RAII wrappers around libav* heap allocations
// ---------------------------------------------------------------------------

pub struct AvBufferRef {
    ptr: *mut ffi::AVBufferRef,
}

impl AvBufferRef {
    pub fn from_raw(ptr: *mut ffi::AVBufferRef) -> Option<Self> {
        if ptr.is_null() {
            None
        } else {
            Some(Self { ptr })
        }
    }

    pub fn try_clone(&self) -> Option<Self> {
        Self::from_raw(unsafe { ffi::av_buffer_ref(self.ptr) })
    }

    pub fn as_ptr(&self) -> *mut ffi::AVBufferRef {
        self.ptr
    }

    pub fn data_addr(&self) -> usize {
        unsafe { (*self.ptr).data as usize }
    }
}

impl Drop for AvBufferRef {
    fn drop(&mut self) {
        if !self.ptr.is_null() {
            unsafe { ffi::av_buffer_unref(&mut self.ptr) };
        }
    }
}

pub struct AvPacket {
    ptr: *mut ffi::AVPacket,
}

impl AvPacket {
    pub fn alloc() -> Option<Self> {
        let ptr = unsafe { ffi::av_packet_alloc() };
        if ptr.is_null() {
            None
        } else {
            Some(Self { ptr })
        }
    }

    pub fn as_ptr(&self) -> *const ffi::AVPacket {
        self.ptr
    }

    pub fn as_mut_ptr(&mut self) -> *mut ffi::AVPacket {
        self.ptr
    }

    pub fn unref(&mut self) {
        unsafe { ffi::av_packet_unref(self.ptr) };
    }
}

impl Drop for AvPacket {
    fn drop(&mut self) {
        if !self.ptr.is_null() {
            unsafe { ffi::av_packet_free(&mut self.ptr) };
        }
    }
}

pub struct AvFrame {
    ptr: *mut ffi::AVFrame,
}

impl AvFrame {
    pub fn alloc() -> Option<Self> {
        let ptr = unsafe { ffi::av_frame_alloc() };
        if ptr.is_null() {
            None
        } else {
            Some(Self { ptr })
        }
    }

    pub fn as_ptr(&self) -> *const ffi::AVFrame {
        self.ptr
    }

    pub fn as_mut_ptr(&mut self) -> *mut ffi::AVFrame {
        self.ptr
    }

    pub fn unref(&mut self) {
        unsafe { ffi::av_frame_unref(self.ptr) };
    }
}

impl Drop for AvFrame {
    fn drop(&mut self) {
        if !self.ptr.is_null() {
            unsafe { ffi::av_frame_free(&mut self.ptr) };
        }
    }
}

pub struct AvCodecCtx {
    ptr: *mut ffi::AVCodecContext,
}

impl AvCodecCtx {
    pub fn alloc(codec: *const ffi::AVCodec) -> Option<Self> {
        let ptr = unsafe { ffi::avcodec_alloc_context3(codec) };
        if ptr.is_null() {
            None
        } else {
            Some(Self { ptr })
        }
    }

    pub fn as_ptr(&self) -> *const ffi::AVCodecContext {
        self.ptr
    }

    pub fn as_mut_ptr(&mut self) -> *mut ffi::AVCodecContext {
        self.ptr
    }
}

/// Reports whether `ctx`'s underlying encoder advertises
/// `AV_CODEC_CAP_ENCODER_FLUSH`, meaning `avcodec_flush_buffers(ctx)` cleanly
/// resets the drained EOF state for reuse across consecutive VOD batches.
pub unsafe fn codec_supports_encoder_flush(ctx: *const ffi::AVCodecContext) -> bool {
    if ctx.is_null() {
        return false;
    }
    let codec = (*ctx).codec;
    if codec.is_null() {
        return false;
    }
    ((*codec).capabilities as u32 & (ffi::AV_CODEC_CAP_ENCODER_FLUSH as u32)) != 0
}

impl Drop for AvCodecCtx {
    fn drop(&mut self) {
        if !self.ptr.is_null() {
            unsafe { ffi::avcodec_free_context(&mut self.ptr) };
        }
    }
}

pub struct AvFilterGraph {
    ptr: *mut ffi::AVFilterGraph,
}

impl AvFilterGraph {
    pub fn alloc() -> Option<Self> {
        let ptr = unsafe { ffi::avfilter_graph_alloc() };
        if ptr.is_null() {
            None
        } else {
            Some(Self { ptr })
        }
    }

    pub fn as_mut_ptr(&mut self) -> *mut ffi::AVFilterGraph {
        self.ptr
    }
}

impl Drop for AvFilterGraph {
    fn drop(&mut self) {
        if !self.ptr.is_null() {
            unsafe { ffi::avfilter_graph_free(&mut self.ptr) };
        }
    }
}

pub struct AvDict {
    ptr: *mut ffi::AVDictionary,
}

impl AvDict {
    pub fn new() -> Self {
        Self {
            ptr: ptr::null_mut(),
        }
    }

    pub fn set(&mut self, key: &str, val: &str) {
        if let (Some(k), Some(v)) = (to_cstring(key), to_cstring(val)) {
            unsafe {
                ffi::av_dict_set(&mut self.ptr, k.as_ptr(), v.as_ptr(), 0);
            }
        }
    }

    pub fn as_mut_ptr_ptr(&mut self) -> *mut *mut ffi::AVDictionary {
        &mut self.ptr
    }
}

impl Drop for AvDict {
    fn drop(&mut self) {
        if !self.ptr.is_null() {
            unsafe { ffi::av_dict_free(&mut self.ptr) };
        }
    }
}

pub struct SwrCtx {
    ptr: *mut ffi::SwrContext,
}

impl SwrCtx {
    pub fn from_raw(ptr: *mut ffi::SwrContext) -> Option<Self> {
        if ptr.is_null() {
            None
        } else {
            Some(Self { ptr })
        }
    }

    pub fn as_mut_ptr(&mut self) -> *mut ffi::SwrContext {
        self.ptr
    }
}

impl Drop for SwrCtx {
    fn drop(&mut self) {
        if !self.ptr.is_null() {
            unsafe { ffi::swr_free(&mut self.ptr) };
        }
    }
}

fn is_yuvj_pix_fmt(fmt: ffi::AVPixelFormat) -> bool {
    matches!(
        fmt,
        ffi::AV_PIX_FMT_YUVJ420P
            | ffi::AV_PIX_FMT_YUVJ422P
            | ffi::AV_PIX_FMT_YUVJ444P
            | ffi::AV_PIX_FMT_YUVJ440P
            | ffi::AV_PIX_FMT_YUVJ411P
    )
}

fn sws_cs_from_av_colorspace(cs: ffi::AVColorSpace) -> c_int {
    match cs {
        ffi::AVCOL_SPC_BT709 => ffi::SWS_CS_ITU709 as c_int,
        ffi::AVCOL_SPC_FCC => ffi::SWS_CS_FCC as c_int,
        ffi::AVCOL_SPC_SMPTE240M => ffi::SWS_CS_SMPTE240M as c_int,
        ffi::AVCOL_SPC_BT2020_NCL | ffi::AVCOL_SPC_BT2020_CL => ffi::SWS_CS_BT2020 as c_int,
        _ => ffi::SWS_CS_ITU601 as c_int,
    }
}

/// RAII wrapper around `libswscale`'s `SwsContext` for direct SIMD scaling and
/// pixel-format conversion without constructing an `AVFilterGraph`.
pub struct SwsScaler {
    ptr: *mut ffi::SwsContext,
}

impl SwsScaler {
    pub fn new() -> Self {
        Self {
            ptr: ptr::null_mut(),
        }
    }

    /// Scales and converts `src` into `dst` (which must already have its target
    /// `width`, `height`, `format`, and allocated plane buffers). Reuses the
    /// cached `SwsContext` whenever input/output geometry and formats match.
    pub fn scale_frame(
        &mut self,
        src: *const ffi::AVFrame,
        dst: *mut ffi::AVFrame,
        src_color_space: ffi::AVColorSpace,
        src_color_range: ffi::AVColorRange,
        dst_color_space: ffi::AVColorSpace,
        dst_color_range: ffi::AVColorRange,
        flags: c_int,
    ) -> Result<(), String> {
        if src.is_null() || dst.is_null() {
            return Err("sws_scale: null src or dst AVFrame".to_string());
        }
        unsafe {
            let s = &*src;
            let d = &mut *dst;
            let src_fmt = s.format as ffi::AVPixelFormat;
            let dst_fmt = d.format as ffi::AVPixelFormat;
            if s.width <= 0 || s.height <= 0 || d.width <= 0 || d.height <= 0 {
                return Err(format!(
                    "sws_scale: invalid dimensions {}x{} -> {}x{}",
                    s.width, s.height, d.width, d.height
                ));
            }
            let ctx = ffi::sws_getCachedContext(
                self.ptr,
                s.width,
                s.height,
                src_fmt,
                d.width,
                d.height,
                dst_fmt,
                flags,
                ptr::null_mut(),
                ptr::null_mut(),
                ptr::null(),
            );
            if ctx.is_null() {
                return Err(format!(
                    "sws_getCachedContext failed ({}x{} {} -> {}x{} {})",
                    s.width,
                    s.height,
                    pix_fmt_name(src_fmt).unwrap_or_else(|| src_fmt.to_string()),
                    d.width,
                    d.height,
                    pix_fmt_name(dst_fmt).unwrap_or_else(|| dst_fmt.to_string())
                ));
            }
            self.ptr = ctx;

            let eff_src_cs = if s.colorspace != ffi::AVCOL_SPC_UNSPECIFIED {
                s.colorspace
            } else {
                src_color_space
            };
            let eff_src_range = if s.color_range != ffi::AVCOL_RANGE_UNSPECIFIED {
                s.color_range
            } else {
                src_color_range
            };
            let src_full: c_int = if eff_src_range == ffi::AVCOL_RANGE_JPEG || is_yuvj_pix_fmt(src_fmt) {
                1
            } else {
                0
            };
            let dst_full: c_int = if dst_color_range == ffi::AVCOL_RANGE_JPEG || is_yuvj_pix_fmt(dst_fmt) {
                1
            } else {
                0
            };
            let inv_table = ffi::sws_getCoefficients(sws_cs_from_av_colorspace(eff_src_cs));
            let table = ffi::sws_getCoefficients(sws_cs_from_av_colorspace(dst_color_space));
            // Best-effort: sws_setColorspaceDetails returns -1 for non-YUV formats (e.g. RGBA/PAL8),
            // which libswscale converts directly via its internal format table.
            let _ = ffi::sws_setColorspaceDetails(
                self.ptr,
                inv_table,
                src_full,
                table,
                dst_full,
                0,
                1 << 16,
                1 << 16,
            );

            let out_h = ffi::sws_scale(
                self.ptr,
                s.data.as_ptr() as *const *const u8,
                s.linesize.as_ptr(),
                0,
                s.height,
                d.data.as_mut_ptr(),
                d.linesize.as_ptr(),
            );
            if out_h <= 0 {
                return Err(format!("sws_scale returned {}", out_h));
            }
            d.colorspace = dst_color_space;
            d.color_range = dst_color_range;
        }
        Ok(())
    }
}

impl Default for SwsScaler {
    fn default() -> Self {
        Self::new()
    }
}

impl Drop for SwsScaler {
    fn drop(&mut self) {
        if !self.ptr.is_null() {
            unsafe { ffi::sws_freeContext(self.ptr) };
            self.ptr = ptr::null_mut();
        }
    }
}

pub struct AvAudioFifo {
    ptr: *mut ffi::AVAudioFifo,
}

impl AvAudioFifo {
    pub fn alloc(sample_fmt: ffi::AVSampleFormat, channels: c_int, nb_samples: c_int) -> Option<Self> {
        let ptr = unsafe { ffi::av_audio_fifo_alloc(sample_fmt, channels, nb_samples) };
        if ptr.is_null() {
            None
        } else {
            Some(Self { ptr })
        }
    }

    pub fn as_mut_ptr(&mut self) -> *mut ffi::AVAudioFifo {
        self.ptr
    }

    pub fn size(&self) -> c_int {
        unsafe { ffi::av_audio_fifo_size(self.ptr) }
    }
}

impl Drop for AvAudioFifo {
    fn drop(&mut self) {
        if !self.ptr.is_null() {
            unsafe { ffi::av_audio_fifo_free(self.ptr) };
        }
    }
}

pub struct AvChannelLayout {
    pub inner: ffi::AVChannelLayout,
}

impl AvChannelLayout {
    pub fn zeroed() -> Self {
        Self {
            inner: unsafe { std::mem::zeroed() },
        }
    }
}

impl Drop for AvChannelLayout {
    fn drop(&mut self) {
        unsafe { ffi::av_channel_layout_uninit(&mut self.inner) };
    }
}

pub struct AvSamplesBuf {
    pub data: *mut *mut u8,
}

impl AvSamplesBuf {
    pub fn alloc(
        nb_channels: c_int,
        nb_samples: c_int,
        sample_fmt: ffi::AVSampleFormat,
    ) -> Result<Self, c_int> {
        let mut data: *mut *mut u8 = ptr::null_mut();
        let mut linesize: c_int = 0;
        let err = unsafe {
            ffi::av_samples_alloc_array_and_samples(
                &mut data,
                &mut linesize,
                nb_channels,
                nb_samples,
                sample_fmt,
                0,
            )
        };
        if err < 0 {
            Err(err)
        } else {
            Ok(Self { data })
        }
    }
}

impl Drop for AvSamplesBuf {
    fn drop(&mut self) {
        if !self.data.is_null() {
            unsafe {
                ffi::av_freep(self.data as *mut c_void);
                ffi::av_freep((&mut self.data) as *mut *mut *mut u8 as *mut c_void);
            }
        }
    }
}

pub struct AvIoCtx {
    ptr: *mut ffi::AVIOContext,
}

impl AvIoCtx {
    pub fn from_raw(ptr: *mut ffi::AVIOContext) -> Option<Self> {
        if ptr.is_null() {
            None
        } else {
            Some(Self { ptr })
        }
    }
}

impl Drop for AvIoCtx {
    fn drop(&mut self) {
        if !self.ptr.is_null() {
            unsafe {
                ffi::av_freep(&mut (*self.ptr).buffer as *mut *mut u8 as *mut c_void);
                ffi::avio_context_free(&mut self.ptr);
            }
        }
    }
}

// ---------------------------------------------------------------------------
// Custom AVIO callbacks and RAII input/output format contexts
// ---------------------------------------------------------------------------

unsafe extern "C" fn avio_interrupt_cb(opaque: *mut c_void) -> c_int {
    if opaque.is_null() {
        return 0;
    }
    let cancel = &*(opaque as *const CancelState);
    if cancel.is_canceled_or_shutdown() {
        1
    } else {
        0
    }
}

struct PipeInputAvioOpaque {
    file: File,
    cancel: Arc<CancelState>,
}

unsafe extern "C" fn pipe_avio_read(opaque: *mut c_void, dst: *mut u8, buf_size: c_int) -> c_int {
    if buf_size <= 0 || opaque.is_null() || dst.is_null() {
        return 0;
    }
    let st = &*(opaque as *const PipeInputAvioOpaque);
    if st.cancel.is_canceled_or_shutdown() {
        return av_err_exit();
    }
    let slice = std::slice::from_raw_parts_mut(dst, buf_size as usize);
    let mut f = &st.file;
    loop {
        match f.read(slice) {
            Ok(0) => return av_err_eof(),
            Ok(n) => return n as c_int,
            Err(e) if e.kind() == io::ErrorKind::Interrupted => {
                if st.cancel.is_canceled_or_shutdown() {
                    return av_err_exit();
                }
                continue;
            }
            Err(_) => return av_err_eof(),
        }
    }
}

struct FileSeekableAvioOpaque {
    file: File,
    pos: AtomicU64,
    size: u64,
    cancel: Arc<CancelState>,
}

unsafe extern "C" fn file_seekable_avio_read(
    opaque: *mut c_void,
    dst: *mut u8,
    buf_size: c_int,
) -> c_int {
    if buf_size <= 0 || opaque.is_null() || dst.is_null() {
        return 0;
    }
    let st = &*(opaque as *const FileSeekableAvioOpaque);
    if st.cancel.is_canceled_or_shutdown() {
        return av_err_exit();
    }
    let slice = std::slice::from_raw_parts_mut(dst, buf_size as usize);
    let pos = st.pos.load(Ordering::Relaxed);
    loop {
        match st.file.read_at(slice, pos) {
            Ok(0) => return av_err_eof(),
            Ok(n) => {
                st.pos.store(pos + (n as u64), Ordering::Relaxed);
                return n as c_int;
            }
            Err(e) if e.kind() == io::ErrorKind::Interrupted => {
                if st.cancel.is_canceled_or_shutdown() {
                    return av_err_exit();
                }
                continue;
            }
            Err(_) => return av_err_eof(),
        }
    }
}

unsafe extern "C" fn file_seekable_avio_seek(
    opaque: *mut c_void,
    offset: i64,
    whence: c_int,
) -> i64 {
    if opaque.is_null() {
        return -1;
    }
    let st = &*(opaque as *const FileSeekableAvioOpaque);
    if (whence & (ffi::AVSEEK_SIZE as c_int)) != 0 {
        return st.size as i64;
    }
    let base_whence = whence & !(ffi::AVSEEK_FORCE as c_int);
    let new_pos: i64 = match base_whence {
        0 => offset,                                                        // SEEK_SET
        1 => (st.pos.load(Ordering::Relaxed) as i64).saturating_add(offset), // SEEK_CUR
        2 => (st.size as i64).saturating_add(offset),                       // SEEK_END
        _ => return -1,
    };
    if new_pos < 0 {
        return -1;
    }
    st.pos.store(new_pos as u64, Ordering::Relaxed);
    new_pos
}

#[allow(dead_code)]
enum InputAvioOpaque {
    Pipe(Box<PipeInputAvioOpaque>),
    SeekableFile(Box<FileSeekableAvioOpaque>),
}

pub struct OutputAvioState {
    file: File,
    cancel: Arc<CancelState>,
    write_failed: AtomicBool,
    framer: Option<RefCell<goby_mediaframe::MediaFrameMuxSink>>,
}

unsafe extern "C" fn file_avio_write(
    opaque: *mut c_void,
    buf: *const u8,
    buf_size: c_int,
) -> c_int {
    if opaque.is_null() {
        return av_err_epipe();
    }
    let st = &*(opaque as *const OutputAvioState);
    if st.cancel.is_canceled_or_shutdown() {
        return av_err_exit();
    }
    if buf_size <= 0 {
        return 0;
    }
    let slice = std::slice::from_raw_parts(buf, buf_size as usize);
    let mut f = &st.file;
    let res = match &st.framer {
        Some(cell) => cell.borrow_mut().push_bytes(slice, &mut f),
        None => f.write_all(slice),
    };
    if res.is_err() {
        st.write_failed.store(true, Ordering::SeqCst);
        return av_err_epipe();
    }
    buf_size
}

/// RAII wrapper around an opened input `AVFormatContext` and optional custom `AVIOContext`.
/// Guarantees `avformat_close_input` runs BEFORE freeing custom `AVIOContext` and opaques.
pub struct AvFormatInput {
    fmt: *mut ffi::AVFormatContext,
    pb: Option<AvIoCtx>,
    _read_opaque: Option<InputAvioOpaque>,
    _cancel: Arc<CancelState>,
    seekable: bool,
}

impl AvFormatInput {
    pub fn open(
        job: &JobStartPayload,
        in_file: Option<File>,
        cancel: &Arc<CancelState>,
    ) -> Result<Self, JobResult> {
        let mut input = Self::open_headers(job, in_file, cancel)?;
        input.find_stream_info()?;
        Ok(input)
    }

    /// Only for consumers which can validate all required parameters from
    /// demuxer headers. Fall back to find_stream_info on the same input.
    pub fn open_headers(
        job: &JobStartPayload,
        in_file: Option<File>,
        cancel: &Arc<CancelState>,
    ) -> Result<Self, JobResult> {
        let mut fmt = unsafe { ffi::avformat_alloc_context() };
        if fmt.is_null() {
            return Err(JobResult::error(
                "oom",
                false,
                "failed to allocate input format context",
            ));
        }

        unsafe {
            (*fmt).interrupt_callback.callback = Some(avio_interrupt_cb);
            (*fmt).interrupt_callback.opaque = Arc::as_ptr(cancel) as *mut c_void;
        }

        let ifmt = if !job.input_format.is_empty() {
            to_cstring(&job.input_format)
                .map(|cs| unsafe { ffi::av_find_input_format(cs.as_ptr()) })
                .unwrap_or(ptr::null())
        } else {
            ptr::null()
        };

        let mut pb_guard: Option<AvIoCtx> = None;
        let mut read_opaque: Option<InputAvioOpaque> = None;
        let seekable: bool;

        let err = if let Some(file) = in_file {
            let io_buf = unsafe { ffi::av_malloc(AVIO_BUF_SIZE) as *mut u8 };
            if io_buf.is_null() {
                unsafe { ffi::avformat_free_context(fmt) };
                return Err(JobResult::error(
                    "oom",
                    false,
                    "failed to allocate input AVIO buffer",
                ));
            }

            let meta = file.metadata().ok();
            let is_seekable = meta.as_ref().map(|m| m.is_file()).unwrap_or(false);
            seekable = is_seekable;

            let pb = if is_seekable {
                let size = meta.map(|m| m.len()).unwrap_or(0);
                let opaque = Box::new(FileSeekableAvioOpaque {
                    file,
                    pos: AtomicU64::new(0),
                    size,
                    cancel: Arc::clone(cancel),
                });
                let opaque_ptr = (&*opaque as *const FileSeekableAvioOpaque) as *mut c_void;
                let pb = unsafe {
                    ffi::avio_alloc_context(
                        io_buf,
                        AVIO_BUF_SIZE as c_int,
                        0,
                        opaque_ptr,
                        Some(file_seekable_avio_read),
                        None,
                        Some(file_seekable_avio_seek),
                    )
                };
                read_opaque = Some(InputAvioOpaque::SeekableFile(opaque));
                pb
            } else {
                let opaque = Box::new(PipeInputAvioOpaque {
                    file,
                    cancel: Arc::clone(cancel),
                });
                let opaque_ptr = (&*opaque as *const PipeInputAvioOpaque) as *mut c_void;
                let pb = unsafe {
                    ffi::avio_alloc_context(
                        io_buf,
                        AVIO_BUF_SIZE as c_int,
                        0,
                        opaque_ptr,
                        Some(pipe_avio_read),
                        None,
                        None,
                    )
                };
                read_opaque = Some(InputAvioOpaque::Pipe(opaque));
                pb
            };

            if pb.is_null() {
                unsafe {
                    ffi::av_free(io_buf as *mut c_void);
                    ffi::avformat_free_context(fmt);
                }
                return Err(JobResult::error(
                    "oom",
                    false,
                    "failed to allocate input AVIOContext",
                ));
            }
            unsafe {
                (*fmt).pb = pb;
                (*fmt).flags |= ffi::AVFMT_FLAG_CUSTOM_IO as c_int;
            }
            pb_guard = AvIoCtx::from_raw(pb);

            unsafe { ffi::avformat_open_input(&mut fmt, ptr::null(), ifmt, ptr::null_mut()) }
        } else if job.input_mode == "range_url" || job.input_mode == "local_file" {
            seekable = true;
            if job.input_url.is_empty() {
                unsafe { ffi::avformat_free_context(fmt) };
                return Err(JobResult::error(
                    "invalid_request",
                    false,
                    format!("{} requires non-empty input_url", job.input_mode),
                ));
            }
            let url = match to_cstring(&job.input_url) {
                Some(u) => u,
                None => {
                    unsafe { ffi::avformat_free_context(fmt) };
                    return Err(JobResult::error(
                        "invalid_request",
                        false,
                        "input_url contains embedded NUL byte",
                    ));
                }
            };
            let mut opts = AvDict::new();
            if job.input_mode == "range_url" {
                opts.set("protocol_whitelist", "http,https,tcp,tls");
                opts.set("reconnect", "1");
                opts.set("reconnect_streamed", "1");
                opts.set("reconnect_delay_max", "5");
                opts.set("rw_timeout", "15000000");
            } else {
                opts.set("protocol_whitelist", "file");
            }
            unsafe {
                ffi::avformat_open_input(&mut fmt, url.as_ptr(), ifmt, opts.as_mut_ptr_ptr())
            }
        } else {
            unsafe { ffi::avformat_free_context(fmt) };
            return Err(JobResult::error(
                "invalid_request",
                false,
                format!(
                    "input_mode '{}' requires an attached 'in' fd",
                    job.input_mode
                ),
            ));
        };

        if err < 0 {
            // avformat_open_input already freed `fmt` on error; pb_guard drops automatically.
            drop(pb_guard);
            drop(read_opaque);
            if cancel.is_canceled_or_shutdown() {
                return Err(JobResult::canceled(0));
            }
            return Err(JobResult::error(
                "input_open_failed",
                true,
                format!("avformat_open_input failed: {}", av_err_string(err)),
            ));
        }

        Ok(Self {
            fmt,
            pb: pb_guard,
            _read_opaque: read_opaque,
            _cancel: Arc::clone(cancel),
            seekable,
        })
    }

    pub fn find_stream_info(&mut self) -> Result<(), JobResult> {
        let probe_err = unsafe { ffi::avformat_find_stream_info(self.fmt, ptr::null_mut()) };
        if probe_err < 0 {
            if self._cancel.is_canceled_or_shutdown() {
                return Err(JobResult::canceled(0));
            }
            return Err(JobResult::error(
                "probe_failed",
                true,
                format!(
                    "avformat_find_stream_info failed: {}",
                    av_err_string(probe_err)
                ),
            ));
        }

        Ok(())
    }

    pub fn as_mut_ptr(&mut self) -> *mut ffi::AVFormatContext {
        self.fmt
    }

    pub fn is_seekable(&self) -> bool {
        self.seekable
    }

    /// Clears transient EOF/cancel error flags on custom AVIO and flushes
    /// buffered demuxer packets prior to an in-place `av_seek_frame`.
    pub fn reset_for_seek(&mut self) {
        unsafe {
            if !self.fmt.is_null() {
                if !(*self.fmt).pb.is_null() {
                    (*(*self.fmt).pb).eof_reached = 0;
                    (*(*self.fmt).pb).error = 0;
                }
                ffi::avformat_flush(self.fmt);
            }
        }
    }
}

impl Drop for AvFormatInput {
    fn drop(&mut self) {
        if !self.fmt.is_null() {
            unsafe { ffi::avformat_close_input(&mut self.fmt) };
        }
        // Drop custom AVIOContext AFTER avformat_close_input.
        let _ = self.pb.take();
    }
}

/// RAII wrapper around an output CMAF MP4 `AVFormatContext` and custom `AVIOContext`
/// writing directly to an inherited/SCM_RIGHTS output pipe/file descriptor.
/// Guarantees `avformat_free_context` runs BEFORE freeing `AVIOContext` and `OutputAvioState`
/// (which closes the write-end fd to signal clean EOF to the host).
pub struct AvFormatOutput {
    fmt: *mut ffi::AVFormatContext,
    pb: Option<AvIoCtx>,
    io_state: Box<OutputAvioState>,
}

impl AvFormatOutput {
    pub fn open_cmaf_framed(
        out_file: File,
        cancel: &Arc<CancelState>,
        framing: Option<goby_mediaframe::MediaFrameConfig>,
    ) -> Result<Self, JobResult> {
        let mut ofmt: *mut ffi::AVFormatContext = ptr::null_mut();
        let fmt_cstr = CString::new("mp4").unwrap();
        let err = unsafe {
            ffi::avformat_alloc_output_context2(
                &mut ofmt,
                ptr::null(),
                fmt_cstr.as_ptr(),
                ptr::null(),
            )
        };
        if err < 0 || ofmt.is_null() {
            return Err(JobResult::error(
                "mux_init_failed",
                true,
                format!("alloc mp4 output failed: {}", av_err_string(err)),
            ));
        }

        let out_buf = unsafe { ffi::av_malloc(AVIO_BUF_SIZE) as *mut u8 };
        if out_buf.is_null() {
            unsafe { ffi::avformat_free_context(ofmt) };
            return Err(JobResult::error(
                "oom",
                false,
                "failed to allocate output AVIO buffer",
            ));
        }

        let io_state = Box::new(OutputAvioState {
            file: out_file,
            cancel: Arc::clone(cancel),
            write_failed: AtomicBool::new(false),
            framer: framing.map(|cfg| RefCell::new(goby_mediaframe::MediaFrameMuxSink::new(cfg))),
        });
        let opaque_ptr = (&*io_state as *const OutputAvioState) as *mut c_void;

        let pb = unsafe {
            ffi::goby_avio_alloc_write_ctx(
                out_buf,
                AVIO_BUF_SIZE as c_int,
                opaque_ptr,
                Some(file_avio_write),
            )
        };
        if pb.is_null() {
            unsafe {
                ffi::av_free(out_buf as *mut c_void);
                ffi::avformat_free_context(ofmt);
            }
            return Err(JobResult::error(
                "oom",
                false,
                "failed to allocate output AVIOContext",
            ));
        }

        unsafe {
            (*ofmt).pb = pb;
            (*ofmt).flags |= ffi::AVFMT_FLAG_CUSTOM_IO as c_int;
            (*ofmt).avoid_negative_ts = ffi::AVFMT_AVOID_NEG_TS_MAKE_NON_NEGATIVE as c_int;
        }

        Ok(Self {
            fmt: ofmt,
            pb: AvIoCtx::from_raw(pb),
            io_state,
        })
    }

    pub fn as_mut_ptr(&mut self) -> *mut ffi::AVFormatContext {
        self.fmt
    }

    pub fn flush_pb(&mut self) {
        unsafe {
            if !self.fmt.is_null() && !(*self.fmt).pb.is_null() {
                ffi::avio_flush((*self.fmt).pb);
            }
        }
    }

    /// Emits final PART (with FLAG_FINAL_PART), SEG_DONE, and EOS when mediaframe.v1
    /// framing is enabled; a no-op for raw fMP4 output.
    pub fn finish_framing(&mut self) {
        if let Some(cell) = &self.io_state.framer {
            let mut f = &self.io_state.file;
            if cell.borrow_mut().finish(&mut f).is_err() {
                self.io_state.write_failed.store(true, Ordering::SeqCst);
            }
        }
    }

    pub fn write_failed(&self) -> bool {
        self.io_state.write_failed.load(Ordering::SeqCst)
    }
}

impl Drop for AvFormatOutput {
    fn drop(&mut self) {
        if !self.fmt.is_null() {
            unsafe { ffi::avformat_free_context(self.fmt) };
            self.fmt = ptr::null_mut();
        }
        // Drop custom AVIOContext AFTER avformat_free_context, BEFORE io_state.
        let _ = self.pb.take();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn libav_version_and_constants_work() {
        let ver = libav_version_string();
        assert!(ver.starts_with("ffmpeg-"), "unexpected version: {}", ver);
        assert!(av_err_eof() < 0);
        assert!(av_err_eagain() < 0);
        assert!(av_err_exit() < 0);
        assert_eq!(mktag_hvc1(), u32::from_le_bytes(*b"hvc1"));
        assert!(!av_err_string(av_err_eof()).is_empty());
    }

    #[test]
    fn raii_packet_frame_dict_lifecycle() {
        let mut pkt = AvPacket::alloc().expect("packet alloc");
        pkt.unref();
        let mut frame = AvFrame::alloc().expect("frame alloc");
        frame.unref();
        let mut dict = AvDict::new();
        dict.set("preset", "veryfast");
        let q = av_inv_q(rational(24, 1));
        assert_eq!((q.num, q.den), (1, 24));
    }
}
