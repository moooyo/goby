#[cfg(has_harfbuzz_subset)]
use std::collections::{BTreeMap, BTreeSet};
use std::ffi::{c_int, c_void};
use std::fs::File;
use std::io::{Read, Seek, Write};
use std::os::unix::io::AsRawFd;
use std::ptr;
use std::sync::Arc;

use serde::{Deserialize, Serialize};
use serde_json::value::RawValue;

use goby_helper_wire::{
    deserialize_null_default, parse_raw_spec, CancelState, JobInput, JobOutput, JobResult,
    SlabSlice, WireError,
};

/// Maximum input font payload accepted for subsetting or scanning (128 MiB, covers large CJK TTCs).
const MAX_FONT_INPUT_BYTES: usize = 128 << 20;

/// Maximum Unicode codepoints per subsetting request.
#[cfg(has_harfbuzz_subset)]
const MAX_CODEPOINTS: usize = 65_536;

/// Maximum TTC/OTC faces scanned per font file.
#[cfg(has_harfbuzz_subset)]
const MAX_TTC_FACES: u32 = 64;

const PROT_READ: c_int = 0x1;
const MAP_PRIVATE: c_int = 0x2;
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

/// RAII read-only POSIX `mmap(MAP_PRIVATE, PROT_READ)` mapping for zero-copy
/// regular-file font inputs (avoiding up to 128 MiB heap copies on CJK TTCs).
struct MmapReadOnly {
    ptr: *const u8,
    len: usize,
}

impl MmapReadOnly {
    fn try_from_file(file: &mut File, len: usize) -> Option<Self> {
        if len == 0 || len > MAX_FONT_INPUT_BYTES {
            return None;
        }
        // Only map from offset 0 so pre-seeked descriptors fall back cleanly to Read.
        if file.stream_position().ok() != Some(0) {
            return None;
        }
        let raw = unsafe {
            mmap(
                ptr::null_mut(),
                len,
                PROT_READ,
                MAP_PRIVATE,
                file.as_raw_fd(),
                0,
            )
        };
        if raw == MAP_FAILED || raw.is_null() {
            return None;
        }
        Some(Self {
            ptr: raw.cast::<u8>() as *const u8,
            len,
        })
    }

    fn as_slice(&self) -> &[u8] {
        if self.ptr.is_null() || self.len == 0 {
            &[]
        } else {
            unsafe { std::slice::from_raw_parts(self.ptr, self.len) }
        }
    }
}

impl Drop for MmapReadOnly {
    fn drop(&mut self) {
        if !self.ptr.is_null() && self.len > 0 {
            unsafe {
                let _ = munmap(self.ptr as *mut c_void, self.len);
            }
            self.ptr = ptr::null();
            self.len = 0;
        }
    }
}

/// Zero-copy font byte source: resident `memfd` slab slice, read-only `mmap`
/// of a regular file FD, or owned heap fallback for non-seekable pipes.
enum FontInputBytes {
    Slab(SlabSlice),
    Mmap(MmapReadOnly),
    Owned(Vec<u8>),
}

impl FontInputBytes {
    fn from_job_input(source: JobInput) -> Result<Self, JobResult> {
        match source {
            JobInput::Slab(s) => {
                if s.len() > MAX_FONT_INPUT_BYTES {
                    return Err(JobResult::error(
                        "invalid_request",
                        true,
                        format!("font input exceeds {} byte cap", MAX_FONT_INPUT_BYTES),
                    ));
                }
                Ok(Self::Slab(s))
            }
            JobInput::File(mut reader) => {
                if let Ok(meta) = reader.metadata() {
                    if meta.is_file() {
                        let file_len_u64 = meta.len();
                        if file_len_u64 > MAX_FONT_INPUT_BYTES as u64 {
                            return Err(JobResult::error(
                                "invalid_request",
                                true,
                                format!("font input exceeds {} byte cap", MAX_FONT_INPUT_BYTES),
                            ));
                        }
                        let file_len = file_len_u64 as usize;
                        if file_len == 0 {
                            return Ok(Self::Owned(Vec::new()));
                        }
                        if let Some(mapped) = MmapReadOnly::try_from_file(&mut reader, file_len) {
                            return Ok(Self::Mmap(mapped));
                        }
                    }
                }
                let mut buf = Vec::new();
                let mut limited =
                    Read::by_ref(&mut reader).take((MAX_FONT_INPUT_BYTES + 1) as u64);
                if let Err(e) = limited.read_to_end(&mut buf) {
                    return Err(JobResult::error(
                        "io_error",
                        true,
                        format!("read font input failed: {}", e),
                    ));
                }
                if buf.len() > MAX_FONT_INPUT_BYTES {
                    return Err(JobResult::error(
                        "invalid_request",
                        true,
                        format!("font input exceeds {} byte cap", MAX_FONT_INPUT_BYTES),
                    ));
                }
                Ok(Self::Owned(buf))
            }
        }
    }

    fn as_slice(&self) -> &[u8] {
        match self {
            Self::Slab(s) => s.as_slice(),
            Self::Mmap(m) => m.as_slice(),
            Self::Owned(v) => v.as_slice(),
        }
    }
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct SubsetFontSpec {
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub job_id: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub face_index: u32,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub codepoints: Vec<u32>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub output_format: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct SubsetFontOutput {
    pub format: String,
    pub content_type: String,
    pub input_bytes: usize,
    pub output_bytes: usize,
    pub face_index: u32,
    pub face_count: u32,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct ScanFontNamesSpec {
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub job_id: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub max_faces: u32,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ScannedFontFace {
    pub face_index: u32,
    pub family_names: Vec<String>,
    pub full_names: Vec<String>,
    pub postscript_names: Vec<String>,
    pub names: Vec<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ScanFontNamesOutput {
    pub valid: bool,
    pub face_count: u32,
    pub faces: Vec<ScannedFontFace>,
}

pub fn parse_subset_font_spec(v: Option<&RawValue>) -> Result<SubsetFontSpec, WireError> {
    parse_raw_spec(v, "subset_font")
}

pub fn parse_scan_font_names_spec(v: Option<&RawValue>) -> Result<ScanFontNamesSpec, WireError> {
    parse_raw_spec(v, "scan_font_names")
}

#[cfg(has_harfbuzz_subset)]
type HbNameCallback = extern "C" fn(
    face_index: u32,
    name_id: u32,
    utf8_ptr: *const std::ffi::c_char,
    utf8_len: usize,
    user_data: *mut c_void,
);

#[cfg(has_harfbuzz_subset)]
extern "C" {
    fn goby_hb_subset_font(
        in_data: *const u8,
        in_len: usize,
        face_index: u32,
        codepoints: *const u32,
        num_codepoints: usize,
        out_blob: *mut *mut c_void,
        out_data: *mut *const u8,
        out_len: *mut usize,
        out_face_count: *mut u32,
    ) -> c_int;

    fn goby_hb_blob_destroy(blob: *mut c_void);

    fn goby_hb_scan_font_names(
        in_data: *const u8,
        in_len: usize,
        max_faces: u32,
        cb: HbNameCallback,
        user_data: *mut c_void,
        out_face_count: *mut u32,
    ) -> c_int;

    #[cfg(has_woff2enc)]
    fn goby_font_free(ptr: *mut u8);
}

#[cfg(has_woff2enc)]
extern "C" {
    fn goby_ttf_to_woff2(
        in_data: *const u8,
        in_len: usize,
        out_data: *mut *mut u8,
        out_len: *mut usize,
    ) -> c_int;
}

/// RAII owner for an `hb_blob_t*` returned by `goby_hb_subset_font`, allowing
/// direct read-only slice access without an intermediate `malloc`+`memcpy`.
#[cfg(has_harfbuzz_subset)]
struct HbBlobGuard {
    blob: *mut c_void,
    ptr: *const u8,
    len: usize,
}

#[cfg(has_harfbuzz_subset)]
impl HbBlobGuard {
    fn as_slice(&self) -> &[u8] {
        if self.ptr.is_null() || self.len == 0 {
            &[]
        } else {
            unsafe { std::slice::from_raw_parts(self.ptr, self.len) }
        }
    }
}

#[cfg(has_harfbuzz_subset)]
impl Drop for HbBlobGuard {
    fn drop(&mut self) {
        if !self.blob.is_null() {
            unsafe { goby_hb_blob_destroy(self.blob) };
            self.blob = ptr::null_mut();
            self.ptr = ptr::null();
            self.len = 0;
        }
    }
}

#[cfg(all(has_harfbuzz_subset, has_woff2enc))]
struct MallocBuf {
    ptr: *mut u8,
    len: usize,
}

#[cfg(all(has_harfbuzz_subset, has_woff2enc))]
impl MallocBuf {
    fn as_slice(&self) -> &[u8] {
        if self.ptr.is_null() || self.len == 0 {
            &[]
        } else {
            unsafe { std::slice::from_raw_parts(self.ptr, self.len) }
        }
    }
}

#[cfg(all(has_harfbuzz_subset, has_woff2enc))]
impl Drop for MallocBuf {
    fn drop(&mut self) {
        if !self.ptr.is_null() {
            unsafe { goby_font_free(self.ptr) };
            self.ptr = ptr::null_mut();
            self.len = 0;
        }
    }
}

#[cfg(has_harfbuzz_subset)]
enum SubsetFontBuffer {
    HbBlob(HbBlobGuard),
    #[cfg(has_woff2enc)]
    Woff2(MallocBuf),
}

#[cfg(has_harfbuzz_subset)]
impl SubsetFontBuffer {
    fn as_slice(&self) -> &[u8] {
        match self {
            Self::HbBlob(b) => b.as_slice(),
            #[cfg(has_woff2enc)]
            Self::Woff2(w) => w.as_slice(),
        }
    }
}

#[cfg(has_harfbuzz_subset)]
fn detect_sfnt_format(bytes: &[u8]) -> (&'static str, &'static str) {
    if bytes.len() >= 4 && &bytes[0..4] == b"OTTO" {
        ("otf", "font/otf")
    } else {
        ("ttf", "font/ttf")
    }
}

/// Normalizes an ASS or SFNT font name identically to Go's `subtitle.NormalizeASSFontName`:
/// trims whitespace, strips a leading `@` vertical-writing prefix, trims again, and lowercases.
pub fn normalize_ass_font_name(raw: &str) -> String {
    let s = raw.trim();
    let s = s.strip_prefix('@').unwrap_or(s).trim();
    if s.is_empty() {
        String::new()
    } else {
        s.to_lowercase()
    }
}

#[cfg(has_harfbuzz_subset)]
fn subset_font_zero_copy(
    input: &[u8],
    face_index: u32,
    codepoints: &[u32],
    want_woff2: bool,
) -> Result<(SubsetFontBuffer, SubsetFontOutput), String> {
    if input.is_empty() {
        return Err("empty font input".to_string());
    }
    if codepoints.is_empty() {
        return Err("empty codepoints list".to_string());
    }
    if codepoints.len() > MAX_CODEPOINTS {
        return Err(format!(
            "codepoints count {} exceeds limit {}",
            codepoints.len(),
            MAX_CODEPOINTS
        ));
    }

    let mut raw_blob: *mut c_void = ptr::null_mut();
    let mut raw_ptr: *const u8 = ptr::null();
    let mut raw_len: usize = 0;
    let mut face_count: u32 = 0;

    let rc = unsafe {
        goby_hb_subset_font(
            input.as_ptr(),
            input.len(),
            face_index,
            codepoints.as_ptr(),
            codepoints.len(),
            &mut raw_blob,
            &mut raw_ptr,
            &mut raw_len,
            &mut face_count,
        )
    };
    if rc != 0 || raw_blob.is_null() || raw_ptr.is_null() || raw_len == 0 {
        if !raw_blob.is_null() {
            unsafe { goby_hb_blob_destroy(raw_blob) };
        }
        return Err(format!("harfbuzz subset failed (rc={})", rc));
    }
    let sfnt_blob = HbBlobGuard {
        blob: raw_blob,
        ptr: raw_ptr,
        len: raw_len,
    };

    #[cfg(has_woff2enc)]
    if want_woff2 {
        let mut woff_ptr: *mut u8 = ptr::null_mut();
        let mut woff_len: usize = 0;
        let wrc = unsafe {
            goby_ttf_to_woff2(sfnt_blob.ptr, sfnt_blob.len, &mut woff_ptr, &mut woff_len)
        };
        if wrc == 0 && !woff_ptr.is_null() && woff_len > 0 && woff_len < sfnt_blob.len {
            let woff_buf = MallocBuf {
                ptr: woff_ptr,
                len: woff_len,
            };
            let meta = SubsetFontOutput {
                format: "woff2".to_string(),
                content_type: "font/woff2".to_string(),
                input_bytes: input.len(),
                output_bytes: woff_buf.len,
                face_index,
                face_count,
            };
            return Ok((SubsetFontBuffer::Woff2(woff_buf), meta));
        }
        if !woff_ptr.is_null() {
            unsafe { goby_font_free(woff_ptr) };
        }
    }

    #[cfg(not(has_woff2enc))]
    let _ = want_woff2;

    let (fmt, ct) = detect_sfnt_format(sfnt_blob.as_slice());
    let meta = SubsetFontOutput {
        format: fmt.to_string(),
        content_type: ct.to_string(),
        input_bytes: input.len(),
        output_bytes: sfnt_blob.len,
        face_index,
        face_count,
    };
    Ok((SubsetFontBuffer::HbBlob(sfnt_blob), meta))
}

#[cfg(has_harfbuzz_subset)]
pub fn subset_font_bytes(
    input: &[u8],
    face_index: u32,
    codepoints: &[u32],
    want_woff2: bool,
) -> Result<(Vec<u8>, SubsetFontOutput), String> {
    let (buf, meta) = subset_font_zero_copy(input, face_index, codepoints, want_woff2)?;
    Ok((buf.as_slice().to_vec(), meta))
}

#[cfg(not(has_harfbuzz_subset))]
pub fn subset_font_bytes(
    _input: &[u8],
    _face_index: u32,
    _codepoints: &[u32],
    _want_woff2: bool,
) -> Result<(Vec<u8>, SubsetFontOutput), String> {
    Err("harfbuzz-subset not compiled into this helper binary".to_string())
}

#[cfg(has_harfbuzz_subset)]
#[derive(Default)]
struct FaceNameAccum {
    family: BTreeSet<String>,
    full: BTreeSet<String>,
    postscript: BTreeSet<String>,
    normalized: BTreeSet<String>,
}

#[cfg(has_harfbuzz_subset)]
extern "C" fn collect_hb_name_cb(
    face_index: u32,
    name_id: u32,
    utf8_ptr: *const std::ffi::c_char,
    utf8_len: usize,
    user_data: *mut c_void,
) {
    if utf8_ptr.is_null() || utf8_len == 0 || user_data.is_null() {
        return;
    }
    let bytes = unsafe { std::slice::from_raw_parts(utf8_ptr.cast::<u8>(), utf8_len) };
    let Ok(raw_str) = std::str::from_utf8(bytes) else {
        return;
    };
    let trimmed = raw_str.trim();
    if trimmed.is_empty() {
        return;
    }
    let map = unsafe { &mut *(user_data as *mut BTreeMap<u32, FaceNameAccum>) };
    let acc = map.entry(face_index).or_default();
    match name_id {
        1 | 16 => {
            acc.family.insert(trimmed.to_string());
        }
        4 => {
            acc.full.insert(trimmed.to_string());
        }
        6 => {
            acc.postscript.insert(trimmed.to_string());
        }
        _ => {}
    }
    let norm = normalize_ass_font_name(trimmed);
    if !norm.is_empty() {
        acc.normalized.insert(norm);
    }
}

/// Scans SFNT/TTC/OTC font names using HarfBuzz (`hb_face_count` + `hb_ot_name_get_utf8`)
/// over a zero-copy `HB_MEMORY_MODE_READONLY` `hb_blob_t`.
#[cfg(has_harfbuzz_subset)]
pub fn scan_font_names_bytes(input: &[u8], max_faces: u32) -> Result<ScanFontNamesOutput, String> {
    if input.is_empty() {
        return Ok(ScanFontNamesOutput {
            valid: false,
            face_count: 0,
            faces: Vec::new(),
        });
    }
    let limit = if max_faces == 0 || max_faces > MAX_TTC_FACES {
        MAX_TTC_FACES
    } else {
        max_faces
    };
    let mut accum: BTreeMap<u32, FaceNameAccum> = BTreeMap::new();
    let mut face_count: u32 = 0;

    let rc = unsafe {
        goby_hb_scan_font_names(
            input.as_ptr(),
            input.len(),
            limit,
            collect_hb_name_cb,
            (&mut accum as *mut BTreeMap<u32, FaceNameAccum>).cast::<c_void>(),
            &mut face_count,
        )
    };
    if rc == 1 {
        return Ok(ScanFontNamesOutput {
            valid: false,
            face_count: 0,
            faces: Vec::new(),
        });
    }
    if rc < 0 {
        return Err(format!("harfbuzz scan_font_names failed (rc={})", rc));
    }

    let mut faces = Vec::with_capacity(face_count as usize);
    for fi in 0..face_count {
        let acc = accum.remove(&fi).unwrap_or_default();
        faces.push(ScannedFontFace {
            face_index: fi,
            family_names: acc.family.into_iter().collect(),
            full_names: acc.full.into_iter().collect(),
            postscript_names: acc.postscript.into_iter().collect(),
            names: acc.normalized.into_iter().collect(),
        });
    }

    Ok(ScanFontNamesOutput {
        valid: !faces.is_empty(),
        face_count,
        faces,
    })
}

#[cfg(not(has_harfbuzz_subset))]
pub fn scan_font_names_bytes(
    _input: &[u8],
    _max_faces: u32,
) -> Result<ScanFontNamesOutput, String> {
    Err("harfbuzz-subset not compiled into this helper binary".to_string())
}

pub fn run_subset_font(
    spec: &SubsetFontSpec,
    in_source: Option<JobInput>,
    out_file: &mut JobOutput,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    let Some(source) = in_source else {
        return (
            JobResult::error(
                "invalid_request",
                true,
                "subset_font job requires an attached 'in' fd or slab input",
            ),
            None,
        );
    };
    if cancel.is_canceled() {
        return (JobResult::canceled(0), None);
    }

    let input_bytes = match FontInputBytes::from_job_input(source) {
        Ok(b) => b,
        Err(res) => return (res, None),
    };
    if cancel.is_canceled() {
        return (JobResult::canceled(0), None);
    }

    let want_woff2 = !spec.output_format.eq_ignore_ascii_case("sfnt")
        && !spec.output_format.eq_ignore_ascii_case("ttf")
        && !spec.output_format.eq_ignore_ascii_case("otf");

    #[cfg(has_harfbuzz_subset)]
    let subset_res = subset_font_zero_copy(
        input_bytes.as_slice(),
        spec.face_index,
        &spec.codepoints,
        want_woff2,
    );

    #[cfg(not(has_harfbuzz_subset))]
    let subset_res: Result<(Vec<u8>, SubsetFontOutput), String> = subset_font_bytes(
        input_bytes.as_slice(),
        spec.face_index,
        &spec.codepoints,
        want_woff2,
    );

    match subset_res {
        Ok((buf, meta)) => {
            if cancel.is_canceled() {
                return (JobResult::canceled(0), None);
            }
            if let Err(e) = out_file.write_all(buf.as_slice()) {
                return (
                    JobResult::error(
                        "io_error",
                        true,
                        format!("write subset font failed: {}", e),
                    ),
                    None,
                );
            }
            let _ = out_file.flush();
            let val = serde_json::to_value(meta).ok();
            // buf (HbBlobGuard / Woff2 MallocBuf) drops here BEFORE input_bytes (MmapReadOnly).
            drop(buf);
            (JobResult::success(1), val)
        }
        Err(msg) => (JobResult::error("subset_failed", true, msg), None),
    }
}

pub fn run_scan_font_names(
    spec: &ScanFontNamesSpec,
    in_source: Option<JobInput>,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    let Some(source) = in_source else {
        return (
            JobResult::error(
                "invalid_request",
                true,
                "scan_font_names job requires an attached 'in' fd or slab input",
            ),
            None,
        );
    };
    if cancel.is_canceled() {
        return (JobResult::canceled(0), None);
    }

    let input_bytes = match FontInputBytes::from_job_input(source) {
        Ok(b) => b,
        Err(res) => return (res, None),
    };
    if cancel.is_canceled() {
        return (JobResult::canceled(0), None);
    }

    match scan_font_names_bytes(input_bytes.as_slice(), spec.max_faces) {
        Ok(out) => {
            let count = out.face_count as i64;
            let val = serde_json::to_value(out).ok();
            (JobResult::success(count), val)
        }
        Err(msg) => (JobResult::error("scan_font_names_failed", true, msg), None),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parse_subset_font_spec_defaults_and_nulls() {
        let mk = |v: serde_json::Value| RawValue::from_string(v.to_string()).unwrap();
        let minimal = parse_subset_font_spec(Some(mk(serde_json::json!({})).as_ref())).unwrap();
        assert_eq!(minimal.job_id, "");
        assert_eq!(minimal.face_index, 0);
        assert!(minimal.codepoints.is_empty());
        assert_eq!(minimal.output_format, "");

        let with_nulls = parse_subset_font_spec(Some(
            mk(serde_json::json!({
                "job_id": null,
                "face_index": null,
                "codepoints": null,
                "output_format": null,
            }))
            .as_ref(),
        ))
        .unwrap();
        assert_eq!(with_nulls.face_index, 0);
        assert!(with_nulls.codepoints.is_empty());

        let explicit = parse_subset_font_spec(Some(
            mk(serde_json::json!({
                "job_id": "font-1",
                "face_index": 2,
                "codepoints": [65, 66, 20320, 22909],
                "output_format": "woff2",
            }))
            .as_ref(),
        ))
        .unwrap();
        assert_eq!(explicit.job_id, "font-1");
        assert_eq!(explicit.face_index, 2);
        assert_eq!(explicit.codepoints, vec![65, 66, 20320, 22909]);
        assert_eq!(explicit.output_format, "woff2");
    }

    #[test]
    fn parse_scan_font_names_spec_and_normalization() {
        let mk = |v: serde_json::Value| RawValue::from_string(v.to_string()).unwrap();
        let spec = parse_scan_font_names_spec(Some(
            mk(serde_json::json!({ "job_id": "scan-1", "max_faces": 16 })).as_ref(),
        ))
        .unwrap();
        assert_eq!(spec.job_id, "scan-1");
        assert_eq!(spec.max_faces, 16);

        assert_eq!(normalize_ass_font_name("  @Noto Sans CJK SC "), "noto sans cjk sc");
        assert_eq!(normalize_ass_font_name("   "), "");
    }

    #[cfg(has_harfbuzz_subset)]
    fn find_system_font() -> Option<&'static str> {
        let candidates = [
            "/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf",
            "/usr/share/fonts/truetype/liberation/LiberationSans-Regular.ttf",
            "/usr/share/fonts/truetype/noto/NotoSans-Regular.ttf",
        ];
        candidates
            .iter()
            .copied()
            .find(|p| std::path::Path::new(p).exists())
    }

    #[cfg(has_harfbuzz_subset)]
    #[test]
    fn subset_real_system_font_shrinks_and_emits_woff2() {
        let Some(font_path) = find_system_font() else {
            return;
        };
        let raw = std::fs::read(font_path).expect("read system ttf");
        let cps: Vec<u32> = (0x20u32..=0x7Eu32).collect();

        let (out, meta) = subset_font_bytes(&raw, 0, &cps, true).expect("subset system ttf");
        assert!(
            out.len() < raw.len() / 2,
            "expected >50% reduction: raw={} out={}",
            raw.len(),
            out.len()
        );
        assert_eq!(meta.input_bytes, raw.len());
        assert_eq!(meta.output_bytes, out.len());
        assert!(meta.face_count >= 1);

        #[cfg(has_woff2enc)]
        {
            assert_eq!(meta.format, "woff2");
            assert_eq!(meta.content_type, "font/woff2");
            assert_eq!(&out[0..4], b"wOF2");
        }
    }

    #[cfg(has_harfbuzz_subset)]
    #[test]
    fn run_subset_font_zero_copy_mmap_and_scan_font_names() {
        let Some(font_path) = find_system_font() else {
            return;
        };
        let cancel = Arc::new(CancelState::new());

        // 1. Verify zero-copy mmap path on regular File input for scan_font_names.
        let file = File::open(font_path).expect("open system ttf");
        let mapped = FontInputBytes::from_job_input(JobInput::File(file)).expect("mmap font");
        assert!(
            matches!(mapped, FontInputBytes::Mmap(_)),
            "expected regular file input to take zero-copy mmap path"
        );
        let scanned = scan_font_names_bytes(mapped.as_slice(), 0).expect("scan_font_names_bytes");
        assert!(scanned.valid);
        assert!(scanned.face_count >= 1);
        assert_eq!(scanned.faces.len(), scanned.face_count as usize);
        assert!(
            !scanned.faces[0].family_names.is_empty(),
            "expected non-empty family_names, got {:?}",
            scanned.faces[0]
        );
        assert!(
            !scanned.faces[0].names.is_empty(),
            "expected non-empty normalized names"
        );
        drop(mapped);

        // 2. Verify run_scan_font_names job entrypoint over regular File FD.
        let file2 = File::open(font_path).expect("open system ttf");
        let (scan_res, scan_val) = run_scan_font_names(
            &ScanFontNamesSpec {
                job_id: "scan-test".to_string(),
                max_faces: 0,
            },
            Some(JobInput::File(file2)),
            &cancel,
        );
        assert!(scan_res.ok, "run_scan_font_names failed: {:?}", scan_res);
        let parsed: ScanFontNamesOutput =
            serde_json::from_value(scan_val.expect("scan result JSON")).expect("parse scan JSON");
        assert!(parsed.valid && parsed.face_count >= 1);

        // 3. Non-SFNT / WOFF2 payloads return valid=false cleanly.
        let non_sfnt = scan_font_names_bytes(b"wOF200010000garbage", 0).expect("non-sfnt scan");
        assert!(!non_sfnt.valid);
        assert_eq!(non_sfnt.face_count, 0);
        assert!(non_sfnt.faces.is_empty());

        // 4. Verify run_subset_font zero-copy mmap -> direct write_all into output file.
        let file3 = File::open(font_path).expect("open system ttf");
        let out_path = std::env::temp_dir().join(format!(
            "goby-font-mmap-subset-{}.bin",
            std::process::id()
        ));
        let out_f = std::fs::OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&out_path)
            .expect("create temp out file");
        let mut job_out = JobOutput::File(out_f);
        let (sub_res, sub_val) = run_subset_font(
            &SubsetFontSpec {
                job_id: "mmap-subset".to_string(),
                face_index: 0,
                codepoints: (0x20u32..=0x7Eu32).collect(),
                output_format: "woff2".to_string(),
            },
            Some(JobInput::File(file3)),
            &mut job_out,
            &cancel,
        );
        assert!(sub_res.ok, "run_subset_font failed: {:?}", sub_res);
        let meta: SubsetFontOutput =
            serde_json::from_value(sub_val.expect("subset meta")).expect("parse subset meta");
        let written = std::fs::read(&out_path).expect("read written subset");
        let _ = std::fs::remove_file(&out_path);
        assert_eq!(written.len(), meta.output_bytes);
        assert!(written.len() > 0 && written.len() < meta.input_bytes / 2);
    }
}
