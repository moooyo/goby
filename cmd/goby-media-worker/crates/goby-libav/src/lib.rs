use std::ffi::{c_char, c_int, c_void, CStr, CString};
use std::fs::File;
use std::io::{self, Read};
use std::os::unix::fs::{FileExt, MetadataExt};
use std::ptr;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, RwLock};

pub use goby_helper_wire::{CancelState, JobInput, SlabSlice};
use goby_helper_wire::JobResult;

/// File identity fingerprint so a cached `AvFormatInput` is automatically
/// invalidated if the underlying local media file is replaced or modified.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct FileIdentity {
    pub dev: u64,
    pub ino: u64,
    pub size: u64,
    pub mtime_sec: i64,
    pub mtime_nsec: i64,
}

impl FileIdentity {
    pub fn from_file(f: &File) -> Option<Self> {
        let meta = f.metadata().ok()?;
        Some(Self {
            dev: meta.dev(),
            ino: meta.ino(),
            size: meta.len(),
            mtime_sec: meta.mtime(),
            mtime_nsec: meta.mtime_nsec(),
        })
    }

    pub fn from_path(path: &str) -> Option<Self> {
        if path.is_empty() {
            return None;
        }
        let meta = std::fs::metadata(path).ok()?;
        Some(Self {
            dev: meta.dev(),
            ino: meta.ino(),
            size: meta.len(),
            mtime_sec: meta.mtime(),
            mtime_nsec: meta.mtime_nsec(),
        })
    }
}

/// Minimal input descriptor for `AvFormatInput::open` and `open_headers`,
/// decoupling `goby-libav` from transcode-specific `JobStartPayload`.
pub struct OpenInput<'a> {
    pub url: &'a str,
    pub format: &'a str,
    pub file: Option<File>,
    pub slab: Option<SlabSlice>,
}

impl<'a> OpenInput<'a> {
    pub fn new(url: &'a str, format: &'a str, file: Option<File>) -> Self {
        Self {
            url,
            format,
            file,
            slab: None,
        }
    }

    pub fn from_job_input(url: &'a str, format: &'a str, input: Option<JobInput>) -> Self {
        match input {
            Some(JobInput::File(file)) => Self {
                url,
                format,
                file: Some(file),
                slab: None,
            },
            Some(JobInput::Slab(slab)) => Self {
                url,
                format,
                file: None,
                slab: Some(slab),
            },
            None => Self {
                url,
                format,
                file: None,
                slab: None,
            },
        }
    }
}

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
/// Smaller AVIO read buffer for random-seek workloads (`analyze_video`, `build_bif`)
/// to minimize tail over-read of discarded P/B frames on each seek.
pub const AVIO_RANDOM_SEEK_BUF_SIZE: usize = 65536;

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

pub fn av_err_eio() -> c_int {
    unsafe { ffi::goby_averror_eio() }
}

pub fn av_err_invaliddata() -> c_int {
    unsafe { ffi::goby_averror_invaliddata() }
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

pub fn rational(num: i32, den: i32) -> ffi::AVRational {
    ffi::AVRational { num, den }
}

pub fn av_inv_q(q: ffi::AVRational) -> ffi::AVRational {
    ffi::AVRational {
        num: q.den,
        den: q.num,
    }
}

/// Scales a positive `AVRational` by `scale` with half-up rounding, clamping to `u16`.
pub fn scale_av_rational_u16(r: ffi::AVRational, scale: u64) -> u16 {
    if r.den <= 0 || r.num <= 0 {
        return 0;
    }
    let num = (r.num as u128).saturating_mul(scale as u128);
    let den = r.den as u128;
    let rounded = (num + den / 2) / den;
    rounded.min(u16::MAX as u128) as u16
}

/// Scales a positive `AVRational` by `scale` with half-up rounding, clamping to `u32`.
pub fn scale_av_rational_u32(r: ffi::AVRational, scale: u64) -> u32 {
    if r.den <= 0 || r.num <= 0 {
        return 0;
    }
    let num = (r.num as u128).saturating_mul(scale as u128);
    let den = r.den as u128;
    let rounded = (num + den / 2) / den;
    rounded.min(u32::MAX as u128) as u32
}

/// Packs FFmpeg's `AVMasteringDisplayMetadata` into the canonical 24-byte
/// ISO-BMFF `mdcv` box payload (primaries ordered G, B, R per SMPTE ST 2086).
pub fn pack_mastering_display_box(m: &ffi::AVMasteringDisplayMetadata) -> Option<[u8; 24]> {
    if m.has_primaries == 0 || m.has_luminance == 0 {
        return None;
    }
    let mut out = [0u8; 24];
    let mut off = 0usize;
    for idx in [1usize, 2, 0] {
        let x = scale_av_rational_u16(m.display_primaries[idx][0], 50_000);
        let y = scale_av_rational_u16(m.display_primaries[idx][1], 50_000);
        out[off..off + 2].copy_from_slice(&x.to_be_bytes());
        out[off + 2..off + 4].copy_from_slice(&y.to_be_bytes());
        off += 4;
    }
    let wx = scale_av_rational_u16(m.white_point[0], 50_000);
    let wy = scale_av_rational_u16(m.white_point[1], 50_000);
    out[12..14].copy_from_slice(&wx.to_be_bytes());
    out[14..16].copy_from_slice(&wy.to_be_bytes());
    let max_l = scale_av_rational_u32(m.max_luminance, 10_000);
    let min_l = scale_av_rational_u32(m.min_luminance, 10_000);
    out[16..20].copy_from_slice(&max_l.to_be_bytes());
    out[20..24].copy_from_slice(&min_l.to_be_bytes());
    Some(out)
}

/// Packs FFmpeg's `AVContentLightMetadata` into the canonical 4-byte ISO-BMFF
/// `clli` box payload (`MaxCLL`, `MaxFALL`).
pub fn pack_content_light_level_box(c: &ffi::AVContentLightMetadata) -> Option<[u8; 4]> {
    if c.MaxCLL == 0 && c.MaxFALL == 0 {
        return None;
    }
    let mut out = [0u8; 4];
    out[0..2].copy_from_slice(&(c.MaxCLL.min(u16::MAX as u32) as u16).to_be_bytes());
    out[2..4].copy_from_slice(&(c.MaxFALL.min(u16::MAX as u32) as u16).to_be_bytes());
    Some(out)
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

#[cfg(feature = "swresample")]
pub struct SwrCtx {
    ptr: *mut ffi::SwrContext,
}

#[cfg(feature = "swresample")]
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

#[cfg(feature = "swresample")]
impl Drop for SwrCtx {
    fn drop(&mut self) {
        if !self.ptr.is_null() {
            unsafe { ffi::swr_free(&mut self.ptr) };
        }
    }
}

#[cfg(feature = "swscale")]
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

#[cfg(feature = "swscale")]
fn sws_cs_from_av_colorspace(cs: ffi::AVColorSpace) -> c_int {
    match cs {
        ffi::AVCOL_SPC_BT709 => ffi::SWS_CS_ITU709 as c_int,
        ffi::AVCOL_SPC_FCC => ffi::SWS_CS_FCC as c_int,
        ffi::AVCOL_SPC_SMPTE240M => ffi::SWS_CS_SMPTE240M as c_int,
        ffi::AVCOL_SPC_BT2020_NCL | ffi::AVCOL_SPC_BT2020_CL => ffi::SWS_CS_BT2020 as c_int,
        _ => ffi::SWS_CS_ITU601 as c_int,
    }
}

#[cfg(feature = "swscale")]
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct SwsColorspaceKey {
    ctx: *mut ffi::SwsContext,
    src_w: c_int,
    src_h: c_int,
    src_fmt: ffi::AVPixelFormat,
    dst_w: c_int,
    dst_h: c_int,
    dst_fmt: ffi::AVPixelFormat,
    flags: c_int,
    src_sws_cs: c_int,
    src_full: c_int,
    dst_sws_cs: c_int,
    dst_full: c_int,
}

/// RAII wrapper around `libswscale`'s `SwsContext` for direct SIMD scaling and
/// pixel-format conversion without constructing an `AVFilterGraph`.
#[cfg(feature = "swscale")]
pub struct SwsScaler {
    ptr: *mut ffi::SwsContext,
    last_cs: Option<SwsColorspaceKey>,
}

#[cfg(feature = "swscale")]
impl SwsScaler {
    pub fn new() -> Self {
        Self {
            ptr: ptr::null_mut(),
            last_cs: None,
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
                // sws_getCachedContext frees self.ptr internally when parameter
                // reallocation fails; clear it so Drop / subsequent calls never double-free.
                self.ptr = ptr::null_mut();
                self.last_cs = None;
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
            let src_sws_cs = sws_cs_from_av_colorspace(eff_src_cs);
            let dst_sws_cs = sws_cs_from_av_colorspace(dst_color_space);
            // Include full geometry/format/flags tuple in `last_cs` so allocator
            // pointer reuse (ABA) after `sws_getCachedContext` reallocation never
            // skips `sws_setColorspaceDetails` on a newly created `SwsContext`.
            let cs_key = SwsColorspaceKey {
                ctx: self.ptr,
                src_w: s.width,
                src_h: s.height,
                src_fmt,
                dst_w: d.width,
                dst_h: d.height,
                dst_fmt,
                flags,
                src_sws_cs,
                src_full,
                dst_sws_cs,
                dst_full,
            };
            if self.last_cs != Some(cs_key) {
                let inv_table = ffi::sws_getCoefficients(src_sws_cs);
                let table = ffi::sws_getCoefficients(dst_sws_cs);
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
                self.last_cs = Some(cs_key);
            }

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

#[cfg(feature = "swscale")]
impl Default for SwsScaler {
    fn default() -> Self {
        Self::new()
    }
}

#[cfg(feature = "swscale")]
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

/// Rebindable cancellation handle attached to an `AvFormatInput`'s libav
/// `interrupt_callback` and custom AVIO opaques. Cached local demuxers bind
/// the currently active job's `CancelState` on checkout and unbind on return
/// to the pool so slow disk/network reads remain interruptible without a
/// canceled job ever poisoning subsequent jobs.
#[derive(Debug, Default)]
pub struct CancelSlot {
    inner: RwLock<Option<Arc<CancelState>>>,
}

impl CancelSlot {
    pub fn new(initial: Option<Arc<CancelState>>) -> Self {
        Self {
            inner: RwLock::new(initial),
        }
    }

    pub fn bind(&self, cancel: Arc<CancelState>) {
        let mut g = self.inner.write().unwrap_or_else(|e| e.into_inner());
        *g = Some(cancel);
    }

    pub fn unbind(&self) {
        let mut g = self.inner.write().unwrap_or_else(|e| e.into_inner());
        *g = None;
    }

    #[inline]
    pub fn is_canceled_or_shutdown(&self) -> bool {
        let g = self.inner.read().unwrap_or_else(|e| e.into_inner());
        g.as_ref()
            .map(|c| c.is_canceled_or_shutdown())
            .unwrap_or(false)
    }
}

unsafe extern "C" fn avio_interrupt_cb(opaque: *mut c_void) -> c_int {
    if opaque.is_null() {
        return 0;
    }
    let cancel = &*(opaque as *const CancelSlot);
    if cancel.is_canceled_or_shutdown() {
        1
    } else {
        0
    }
}

struct PipeInputAvioOpaque {
    file: File,
    cancel: Arc<CancelSlot>,
}

fn av_err_from_io(err: &io::Error) -> c_int {
    match err.raw_os_error() {
        Some(errno) if errno > 0 => -errno,
        _ => av_err_eio(),
    }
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
            Err(e) => {
                if st.cancel.is_canceled_or_shutdown() {
                    return av_err_exit();
                }
                return av_err_from_io(&e);
            }
        }
    }
}

struct FileSeekableAvioOpaque {
    file: File,
    pos: AtomicU64,
    size: u64,
    cancel: Arc<CancelSlot>,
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
            Err(e) => {
                if st.cancel.is_canceled_or_shutdown() {
                    return av_err_exit();
                }
                return av_err_from_io(&e);
            }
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

struct SlabAvioOpaque {
    slab: SlabSlice,
    pos: AtomicU64,
    cancel: Arc<CancelSlot>,
}

unsafe extern "C" fn slab_avio_read(
    opaque: *mut c_void,
    dst: *mut u8,
    buf_size: c_int,
) -> c_int {
    if buf_size <= 0 || opaque.is_null() || dst.is_null() {
        return 0;
    }
    let st = &*(opaque as *const SlabAvioOpaque);
    if st.cancel.is_canceled_or_shutdown() {
        return av_err_exit();
    }
    let src = st.slab.as_slice();
    let pos = st.pos.load(Ordering::Relaxed) as usize;
    if pos >= src.len() {
        return av_err_eof();
    }
    let n = (src.len() - pos).min(buf_size as usize);
    ptr::copy_nonoverlapping(src.as_ptr().add(pos), dst, n);
    st.pos.store((pos + n) as u64, Ordering::Relaxed);
    n as c_int
}

unsafe extern "C" fn slab_avio_seek(
    opaque: *mut c_void,
    offset: i64,
    whence: c_int,
) -> i64 {
    if opaque.is_null() {
        return -1;
    }
    let st = &*(opaque as *const SlabAvioOpaque);
    let size = st.slab.len() as i64;
    if (whence & (ffi::AVSEEK_SIZE as c_int)) != 0 {
        return size;
    }
    let base_whence = whence & !(ffi::AVSEEK_FORCE as c_int);
    let new_pos: i64 = match base_whence {
        0 => offset,
        1 => (st.pos.load(Ordering::Relaxed) as i64).saturating_add(offset),
        2 => size.saturating_add(offset),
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
    Slab(Box<SlabAvioOpaque>),
}

/// RAII wrapper around an opened input `AVFormatContext` and optional custom `AVIOContext`.
/// Guarantees `avformat_close_input` runs BEFORE freeing custom `AVIOContext` and opaques.
pub struct AvFormatInput {
    fmt: *mut ffi::AVFormatContext,
    pb: Option<AvIoCtx>,
    _read_opaque: Option<InputAvioOpaque>,
    cancel_slot: Arc<CancelSlot>,
    seekable: bool,
}

impl AvFormatInput {
    pub fn open(input: OpenInput<'_>, cancel: &Arc<CancelState>) -> Result<Self, JobResult> {
        Self::open_with_avio_buf_size(input, AVIO_BUF_SIZE, cancel)
    }

    pub fn open_with_avio_buf_size(
        input: OpenInput<'_>,
        avio_buf_size: usize,
        cancel: &Arc<CancelState>,
    ) -> Result<Self, JobResult> {
        let mut fmt_input = Self::open_headers_with_avio_buf_size(input, avio_buf_size, cancel)?;
        fmt_input.find_stream_info()?;
        Ok(fmt_input)
    }

    /// Opens an input for playback/demux with bounded header probing:
    /// - For MKV/WebM/MP4 inputs whose target stream(s) already expose complete
    ///   `codecpar` after `avformat_open_input`, skips `avformat_find_stream_info`
    ///   completely (avoiding 5 MiB / 5s offset-0 cluster reads before seeking).
    /// - Otherwise marks non-target streams (`SUBTITLE`/`ATTACHMENT`/`DATA`/cover-art
    ///   and any stream outside `keep_stream_idx`/`keep_media_type`) `AVDISCARD_ALL`
    ///   and caps `probesize = 2 MiB` / `max_analyze_duration = 2s` before calling
    ///   `avformat_find_stream_info`.
    pub fn open_bounded_playback(
        input: OpenInput<'_>,
        avio_buf_size: usize,
        keep_stream_idx: Option<c_int>,
        keep_media_type: Option<ffi::AVMediaType>,
        cancel: &Arc<CancelState>,
    ) -> Result<Self, JobResult> {
        let mut fmt_input = Self::open_headers_with_avio_buf_size(input, avio_buf_size, cancel)?;
        if !unsafe {
            has_complete_playback_headers(fmt_input.fmt, keep_stream_idx, keep_media_type)
        } {
            unsafe {
                bound_playback_stream_info(fmt_input.fmt, keep_stream_idx, keep_media_type);
            }
            fmt_input.find_stream_info()?;
        }
        Ok(fmt_input)
    }

    /// Only for consumers which can validate all required parameters from
    /// demuxer headers. Fall back to find_stream_info on the same input.
    pub fn open_headers(
        input: OpenInput<'_>,
        cancel: &Arc<CancelState>,
    ) -> Result<Self, JobResult> {
        Self::open_headers_with_avio_buf_size(input, AVIO_BUF_SIZE, cancel)
    }

    pub fn open_headers_with_avio_buf_size(
        input: OpenInput<'_>,
        avio_buf_size: usize,
        cancel: &Arc<CancelState>,
    ) -> Result<Self, JobResult> {
        let buf_size = avio_buf_size.clamp(8192, AVIO_BUF_SIZE);
        let mut fmt = unsafe { ffi::avformat_alloc_context() };
        if fmt.is_null() {
            return Err(JobResult::error(
                "oom",
                false,
                "failed to allocate input format context",
            ));
        }

        let cancel_slot = Arc::new(CancelSlot::new(Some(Arc::clone(cancel))));
        unsafe {
            (*fmt).interrupt_callback.callback = Some(avio_interrupt_cb);
            (*fmt).interrupt_callback.opaque = Arc::as_ptr(&cancel_slot) as *mut c_void;
        }

        let ifmt = if !input.format.is_empty() {
            to_cstring(input.format)
                .map(|cs| unsafe { ffi::av_find_input_format(cs.as_ptr()) })
                .unwrap_or(ptr::null())
        } else {
            ptr::null()
        };

        let mut pb_guard: Option<AvIoCtx> = None;
        let mut read_opaque: Option<InputAvioOpaque> = None;
        let seekable: bool;

        // Prefer our custom SeekableFile AVIO for local filesystem paths too so
        // `avio_buf_size`, `hint_access_pattern`, and `CancelSlot` all apply uniformly.
        let resolved_file = match input.file {
            Some(f) => Some(f),
            None if input.slab.is_none()
                && !input.url.is_empty()
                && !has_http_scheme(input.url) =>
            {
                let path = input.url.strip_prefix("file://").unwrap_or(input.url);
                File::open(path).ok()
            }
            None => None,
        };

        let err = if let Some(slab) = input.slab {
            let io_buf = unsafe { ffi::av_malloc(buf_size) as *mut u8 };
            if io_buf.is_null() {
                unsafe { ffi::avformat_free_context(fmt) };
                return Err(JobResult::error(
                    "oom",
                    false,
                    "failed to allocate input AVIO buffer",
                ));
            }
            seekable = true;
            let opaque = Box::new(SlabAvioOpaque {
                slab,
                pos: AtomicU64::new(0),
                cancel: Arc::clone(&cancel_slot),
            });
            let opaque_ptr = (&*opaque as *const SlabAvioOpaque) as *mut c_void;
            let pb = unsafe {
                ffi::avio_alloc_context(
                    io_buf,
                    buf_size as c_int,
                    0,
                    opaque_ptr,
                    Some(slab_avio_read),
                    None,
                    Some(slab_avio_seek),
                )
            };
            read_opaque = Some(InputAvioOpaque::Slab(opaque));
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
        } else if let Some(file) = resolved_file {
            let io_buf = unsafe { ffi::av_malloc(buf_size) as *mut u8 };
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
                    cancel: Arc::clone(&cancel_slot),
                });
                let opaque_ptr = (&*opaque as *const FileSeekableAvioOpaque) as *mut c_void;
                let pb = unsafe {
                    ffi::avio_alloc_context(
                        io_buf,
                        buf_size as c_int,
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
                    cancel: Arc::clone(&cancel_slot),
                });
                let opaque_ptr = (&*opaque as *const PipeInputAvioOpaque) as *mut c_void;
                let pb = unsafe {
                    ffi::avio_alloc_context(
                        io_buf,
                        buf_size as c_int,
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
        } else if !input.url.is_empty() {
            seekable = true;
            let url = match to_cstring(input.url) {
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
            if has_http_scheme(input.url) {
                if !is_loopback_http_url(input.url) {
                    unsafe { ffi::avformat_free_context(fmt) };
                    return Err(JobResult::error(
                        "invalid_request",
                        false,
                        "non-loopback http(s) input_url is forbidden",
                    ));
                }
                opts.set("protocol_whitelist", "http,tcp");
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
                "input requires an attached 'in' fd or non-empty input_url",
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
            cancel_slot,
            seekable,
        })
    }

    /// Rebinds this input's libav `interrupt_callback` and custom AVIO opaques
    /// to the active job's `CancelState`.
    pub fn bind_cancel(&self, cancel: &Arc<CancelState>) {
        self.cancel_slot.bind(Arc::clone(cancel));
    }

    /// Unbinds the current job's `CancelState` before returning a warm input to
    /// a session cache so a canceled job cannot poison future checkouts.
    pub fn unbind_cancel(&self) {
        self.cancel_slot.unbind();
    }

    pub fn find_stream_info(&mut self) -> Result<(), JobResult> {
        let probe_err = unsafe { ffi::avformat_find_stream_info(self.fmt, ptr::null_mut()) };
        if probe_err < 0 {
            if self.cancel_slot.is_canceled_or_shutdown() {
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

    /// Advises the OS page cache whether upcoming reads on an attached seekable
    /// file fd will be random-access seeks (`true` -> `POSIX_FADV_RANDOM`) or
    /// sequential streaming (`false` -> `POSIX_FADV_SEQUENTIAL`).
    pub fn hint_access_pattern(&self, random: bool) {
        if let Some(InputAvioOpaque::SeekableFile(ref op)) = self._read_opaque {
            hint_file_access(&op.file, random);
        }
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

/// Advises the OS page cache on Linux whether upcoming reads on `file` are
/// random-access (`true` -> `POSIX_FADV_RANDOM`) or sequential (`false` ->
/// `POSIX_FADV_SEQUENTIAL`). No-op on non-Linux targets.
pub fn hint_file_access(file: &File, random: bool) {
    #[cfg(target_os = "linux")]
    {
        use std::os::unix::io::AsRawFd;
        const POSIX_FADV_RANDOM: c_int = 1;
        const POSIX_FADV_SEQUENTIAL: c_int = 2;
        extern "C" {
            fn posix_fadvise(fd: c_int, offset: i64, len: i64, advice: c_int) -> c_int;
        }
        let advice = if random {
            POSIX_FADV_RANDOM
        } else {
            POSIX_FADV_SEQUENTIAL
        };
        unsafe {
            let _ = posix_fadvise(file.as_raw_fd(), 0, 0, advice);
        }
    }
    #[cfg(not(target_os = "linux"))]
    {
        let _ = (file, random);
    }
}

unsafe fn has_complete_playback_headers(
    fmt: *mut ffi::AVFormatContext,
    keep_stream_idx: Option<c_int>,
    keep_media_type: Option<ffi::AVMediaType>,
) -> bool {
    if fmt.is_null() || (*fmt).iformat.is_null() || (*(*fmt).iformat).name.is_null() {
        return false;
    }
    let name = CStr::from_ptr((*(*fmt).iformat).name).to_string_lossy();
    let is_mkv_or_mp4 = name.split(',').any(|tok| {
        matches!(
            tok.trim().to_ascii_lowercase().as_str(),
            "matroska" | "webm" | "mov" | "mp4" | "m4a" | "3gp"
        )
    });
    if !is_mkv_or_mp4 || (*fmt).streams.is_null() || (*fmt).nb_streams == 0 {
        return false;
    }

    let check_stream = |st: *mut ffi::AVStream| -> bool {
        if st.is_null() || (*st).codecpar.is_null() {
            return false;
        }
        if (*st).time_base.num <= 0 || (*st).time_base.den <= 0 {
            return false;
        }
        let par = &*(*st).codecpar;
        if par.codec_id == ffi::AV_CODEC_ID_NONE {
            return false;
        }
        match par.codec_type {
            ffi::AVMEDIA_TYPE_VIDEO => {
                // Require dimensions + pix_fmt (video transcode needs format != NONE).
                par.width > 0 && par.height > 0 && par.format != ffi::AV_PIX_FMT_NONE as c_int
            }
            ffi::AVMEDIA_TYPE_AUDIO => {
                // Require sample_rate + channels, plus extradata for AAC/Opus/Vorbis/FLAC.
                if par.sample_rate <= 0 || par.ch_layout.nb_channels <= 0 {
                    return false;
                }
                if matches!(
                    par.codec_id,
                    ffi::AV_CODEC_ID_AAC | ffi::AV_CODEC_ID_OPUS | ffi::AV_CODEC_ID_VORBIS
                ) && (par.extradata.is_null() || par.extradata_size <= 0)
                {
                    return false;
                }
                true
            }
            ffi::AVMEDIA_TYPE_SUBTITLE => {
                if matches!(par.codec_id, ffi::AV_CODEC_ID_ASS | ffi::AV_CODEC_ID_SSA) {
                    !par.extradata.is_null() && par.extradata_size > 0
                } else {
                    true
                }
            }
            _ => false,
        }
    };

    let nb = (*fmt).nb_streams as usize;
    if let Some(idx) = keep_stream_idx {
        if idx >= 0 && (idx as usize) < nb {
            let st = *(*fmt).streams.add(idx as usize);
            if let Some(want_ty) = keep_media_type {
                if st.is_null() || (*st).codecpar.is_null() || (*(*st).codecpar).codec_type != want_ty {
                    return false;
                }
            }
            return check_stream(st);
        }
        return false;
    }

    if let Some(want_ty) = keep_media_type {
        let best = ffi::av_find_best_stream(fmt, want_ty, -1, -1, ptr::null_mut(), 0);
        if best >= 0 && (best as usize) < nb {
            return check_stream(*(*fmt).streams.add(best as usize));
        }
        return false;
    }

    false
}

unsafe fn bound_playback_stream_info(
    fmt: *mut ffi::AVFormatContext,
    keep_stream_idx: Option<c_int>,
    keep_media_type: Option<ffi::AVMediaType>,
) {
    if fmt.is_null() {
        return;
    }
    if !(*fmt).streams.is_null() {
        let nb = (*fmt).nb_streams as usize;
        let attached_pic_mask = (ffi::AV_DISPOSITION_ATTACHED_PIC as c_int)
            | (ffi::AV_DISPOSITION_TIMED_THUMBNAILS as c_int);
        for i in 0..nb {
            let st = *(*fmt).streams.add(i);
            if st.is_null() || (*st).codecpar.is_null() {
                continue;
            }
            let ty = (*(*st).codecpar).codec_type;
            let keep = if let Some(idx) = keep_stream_idx {
                if idx >= 0 && (idx as usize) < nb {
                    i as c_int == idx
                } else {
                    keep_media_type.map_or(true, |wt| ty == wt)
                }
            } else if let Some(wt) = keep_media_type {
                ty == wt && !(ty == ffi::AVMEDIA_TYPE_VIDEO && ((*st).disposition & attached_pic_mask) != 0)
            } else {
                !matches!(
                    ty,
                    ffi::AVMEDIA_TYPE_SUBTITLE | ffi::AVMEDIA_TYPE_ATTACHMENT | ffi::AVMEDIA_TYPE_DATA
                ) && !(ty == ffi::AVMEDIA_TYPE_VIDEO && ((*st).disposition & attached_pic_mask) != 0)
            };
            if !keep {
                (*st).discard = ffi::AVDISCARD_ALL;
            }
        }
    }
    const PLAYBACK_PROBE_MAX_BYTES: i64 = 2 * 1024 * 1024;
    const PLAYBACK_PROBE_MAX_US: i64 = 2_000_000;
    if (*fmt).probesize <= 0 || (*fmt).probesize > PLAYBACK_PROBE_MAX_BYTES {
        (*fmt).probesize = PLAYBACK_PROBE_MAX_BYTES;
    }
    if (*fmt).max_analyze_duration <= 0 || (*fmt).max_analyze_duration > PLAYBACK_PROBE_MAX_US {
        (*fmt).max_analyze_duration = PLAYBACK_PROBE_MAX_US;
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

fn has_http_scheme(url: &str) -> bool {
    (url.len() >= 7 && url.as_bytes()[..7].eq_ignore_ascii_case(b"http://"))
        || (url.len() >= 8 && url.as_bytes()[..8].eq_ignore_ascii_case(b"https://"))
}

/// Reports whether `url` is a plain `http://` URL whose authority is strictly
/// a numeric loopback address (`127.0.0.0/8` or `[::1]`) with an optional valid
/// port and no userinfo, control characters, or DNS hostname.
fn is_loopback_http_url(url: &str) -> bool {
    if url.len() < 7 || !url.as_bytes()[..7].eq_ignore_ascii_case(b"http://") {
        return false;
    }
    if url.bytes().any(|b| b < 0x20 || b == 0x7f) {
        return false;
    }
    let rest = &url[7..];
    let authority_end = rest
        .find(|c| c == '/' || c == '?' || c == '#')
        .unwrap_or(rest.len());
    let authority = &rest[..authority_end];
    if authority.is_empty() || authority.contains('@') || authority.contains('\\') {
        return false;
    }

    let validate_port = |port_str: &str| -> bool {
        !port_str.is_empty()
            && port_str.bytes().all(|b| b.is_ascii_digit())
            && matches!(port_str.parse::<u16>(), Ok(p) if p > 0)
    };

    if let Some(after_open) = authority.strip_prefix('[') {
        let Some(close_idx) = after_open.find(']') else {
            return false;
        };
        let host = &after_open[..close_idx];
        let trailing = &after_open[close_idx + 1..];
        if !trailing.is_empty() {
            let Some(port_str) = trailing.strip_prefix(':') else {
                return false;
            };
            if !validate_port(port_str) {
                return false;
            }
        }
        return host
            .parse::<std::net::Ipv6Addr>()
            .map(|ip| ip.is_loopback())
            .unwrap_or(false);
    }

    let host = match authority.split_once(':') {
        Some((h, port_str)) => {
            if !validate_port(port_str) {
                return false;
            }
            h
        }
        None => authority,
    };

    host.parse::<std::net::Ipv4Addr>()
        .map(|ip| ip.is_loopback())
        .unwrap_or(false)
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

    #[test]
    fn loopback_http_url_policy_enforces_strict_loopback_literals() {
        assert!(is_loopback_http_url("http://127.0.0.1:8080/r/deadbeef"));
        assert!(is_loopback_http_url("http://127.0.0.1/r/deadbeef"));
        assert!(is_loopback_http_url("http://[::1]:18080/range/token"));
        assert!(is_loopback_http_url("http://[::1]/range/token"));
        assert!(is_loopback_http_url("HTTP://127.0.0.1:9000/r/abc"));

        for blocked in [
            "https://127.0.0.1:8080/r/deadbeef",
            "https://s3.amazonaws.com/bucket/key.mkv",
            "http://169.254.169.254/latest/meta-data/",
            "http://10.0.0.5:9000/bucket/key.mkv",
            "http://localhost:8080/r/deadbeef",
            "http://127.0.0.1:80@169.254.169.254/latest/meta-data/",
            "http://127.0.0.1\\@169.254.169.254/",
            "http://127.0.0.1.evil.com/movie.mkv",
            "http://[::ffff:127.0.0.1]:8080/r/deadbeef",
            "http://127.0.0.1:0/r/deadbeef",
            "http://127.0.0.1:99999/r/deadbeef",
            "http://127.0.0.1:8080/r/abc\r\nX-Injected: 1",
        ] {
            assert!(has_http_scheme(blocked), "expected http scheme: {}", blocked);
            assert!(
                !is_loopback_http_url(blocked),
                "expected URL to be rejected: {}",
                blocked
            );
        }

        assert!(!has_http_scheme("/tmp/local_movie.mkv"));
        assert!(!has_http_scheme("file:///tmp/local_movie.mkv"));
    }

    #[test]
    fn avformat_open_rejects_non_loopback_http_urls() {
        let cancel = Arc::new(CancelState::new());
        for url in [
            "http://169.254.169.254/latest/meta-data/",
            "https://example.com/movie.mkv",
            "http://127.0.0.1:80@169.254.169.254/",
        ] {
            let err = match AvFormatInput::open_headers(OpenInput::new(url, "", None), &cancel) {
                Ok(_) => panic!("expected AvFormatInput::open_headers to reject {}", url),
                Err(e) => e,
            };
            assert_eq!(err.code, "invalid_request", "url={}", url);
        }
    }

    #[test]
    fn cancel_slot_rebinds_and_unbinds_without_poisoning() {
        let c1 = Arc::new(CancelState::new());
        let c2 = Arc::new(CancelState::new());
        let slot = CancelSlot::new(Some(Arc::clone(&c1)));
        assert!(!slot.is_canceled_or_shutdown());

        c1.set_canceled(true);
        assert!(slot.is_canceled_or_shutdown());

        slot.unbind();
        assert!(!slot.is_canceled_or_shutdown());

        slot.bind(Arc::clone(&c2));
        assert!(!slot.is_canceled_or_shutdown());
        c2.set_shutdown(true);
        assert!(slot.is_canceled_or_shutdown());
    }

    #[cfg(feature = "swscale")]
    #[test]
    fn sws_colorspace_key_detects_geometry_format_and_flags_aba() {
        let same_ptr = 0x1000usize as *mut ffi::SwsContext;
        let base = SwsColorspaceKey {
            ctx: same_ptr,
            src_w: 1920,
            src_h: 1080,
            src_fmt: ffi::AV_PIX_FMT_YUV420P,
            dst_w: 1280,
            dst_h: 720,
            dst_fmt: ffi::AV_PIX_FMT_NV12,
            flags: ffi::SWS_BILINEAR as c_int,
            src_sws_cs: ffi::SWS_CS_ITU709 as c_int,
            src_full: 0,
            dst_sws_cs: ffi::SWS_CS_ITU709 as c_int,
            dst_full: 0,
        };
        assert_ne!(base, SwsColorspaceKey { src_w: 3840, ..base });
        assert_ne!(base, SwsColorspaceKey { src_h: 2160, ..base });
        assert_ne!(base, SwsColorspaceKey { src_fmt: ffi::AV_PIX_FMT_YUV420P10LE, ..base });
        assert_ne!(base, SwsColorspaceKey { dst_w: 640, ..base });
        assert_ne!(base, SwsColorspaceKey { dst_h: 360, ..base });
        assert_ne!(base, SwsColorspaceKey { dst_fmt: ffi::AV_PIX_FMT_YUV420P, ..base });
        assert_ne!(base, SwsColorspaceKey { flags: ffi::SWS_FAST_BILINEAR as c_int, ..base });
    }
}
