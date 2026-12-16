use std::io::{Read, Write};
use std::sync::Arc;

use serde::{Deserialize, Serialize};
use serde_json::value::RawValue;

use goby_helper_wire::{
    deserialize_null_default, parse_raw_spec, CancelState, JobInput, JobOutput, JobResult,
    WireError,
};

/// Maximum input font payload accepted for subsetting (128 MiB, covers large CJK TTCs).
const MAX_FONT_INPUT_BYTES: usize = 128 << 20;

/// Maximum Unicode codepoints per subsetting request.
const MAX_CODEPOINTS: usize = 65_536;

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

pub fn parse_subset_font_spec(v: Option<&RawValue>) -> Result<SubsetFontSpec, WireError> {
    parse_raw_spec(v, "subset_font")
}

#[cfg(has_harfbuzz_subset)]
extern "C" {
    fn goby_hb_subset_font(
        in_data: *const u8,
        in_len: usize,
        face_index: u32,
        codepoints: *const u32,
        num_codepoints: usize,
        out_data: *mut *mut u8,
        out_len: *mut usize,
        out_face_count: *mut u32,
    ) -> std::ffi::c_int;

    fn goby_font_free(ptr: *mut u8);
}

#[cfg(has_woff2enc)]
extern "C" {
    fn goby_ttf_to_woff2(
        in_data: *const u8,
        in_len: usize,
        out_data: *mut *mut u8,
        out_len: *mut usize,
    ) -> std::ffi::c_int;
}

#[cfg(has_harfbuzz_subset)]
struct MallocBuf {
    ptr: *mut u8,
    len: usize,
}

#[cfg(has_harfbuzz_subset)]
impl MallocBuf {
    fn as_slice(&self) -> &[u8] {
        if self.ptr.is_null() || self.len == 0 {
            &[]
        } else {
            unsafe { std::slice::from_raw_parts(self.ptr, self.len) }
        }
    }
}

#[cfg(has_harfbuzz_subset)]
impl Drop for MallocBuf {
    fn drop(&mut self) {
        if !self.ptr.is_null() {
            unsafe { goby_font_free(self.ptr) };
            self.ptr = std::ptr::null_mut();
            self.len = 0;
        }
    }
}

fn detect_sfnt_format(bytes: &[u8]) -> (&'static str, &'static str) {
    if bytes.len() >= 4 && &bytes[0..4] == b"OTTO" {
        ("otf", "font/otf")
    } else {
        ("ttf", "font/ttf")
    }
}

#[cfg(has_harfbuzz_subset)]
pub fn subset_font_bytes(
    input: &[u8],
    face_index: u32,
    codepoints: &[u32],
    want_woff2: bool,
) -> Result<(Vec<u8>, SubsetFontOutput), String> {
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

    let mut raw_ptr: *mut u8 = std::ptr::null_mut();
    let mut raw_len: usize = 0;
    let mut face_count: u32 = 0;

    let rc = unsafe {
        goby_hb_subset_font(
            input.as_ptr(),
            input.len(),
            face_index,
            codepoints.as_ptr(),
            codepoints.len(),
            &mut raw_ptr,
            &mut raw_len,
            &mut face_count,
        )
    };
    if rc != 0 || raw_ptr.is_null() || raw_len == 0 {
        if !raw_ptr.is_null() {
            unsafe { goby_font_free(raw_ptr) };
        }
        return Err(format!("harfbuzz subset failed (rc={})", rc));
    }
    let sfnt_buf = MallocBuf {
        ptr: raw_ptr,
        len: raw_len,
    };

    #[cfg(has_woff2enc)]
    if want_woff2 {
        let mut woff_ptr: *mut u8 = std::ptr::null_mut();
        let mut woff_len: usize = 0;
        let wrc = unsafe {
            goby_ttf_to_woff2(
                sfnt_buf.ptr,
                sfnt_buf.len,
                &mut woff_ptr,
                &mut woff_len,
            )
        };
        if wrc == 0 && !woff_ptr.is_null() && woff_len > 0 && woff_len < sfnt_buf.len {
            let woff_buf = MallocBuf {
                ptr: woff_ptr,
                len: woff_len,
            };
            let out_bytes = woff_buf.as_slice().to_vec();
            let meta = SubsetFontOutput {
                format: "woff2".to_string(),
                content_type: "font/woff2".to_string(),
                input_bytes: input.len(),
                output_bytes: out_bytes.len(),
                face_index,
                face_count,
            };
            return Ok((out_bytes, meta));
        }
        if !woff_ptr.is_null() {
            unsafe { goby_font_free(woff_ptr) };
        }
    }

    #[cfg(not(has_woff2enc))]
    let _ = want_woff2;

    let out_bytes = sfnt_buf.as_slice().to_vec();
    let (fmt, ct) = detect_sfnt_format(&out_bytes);
    let meta = SubsetFontOutput {
        format: fmt.to_string(),
        content_type: ct.to_string(),
        input_bytes: input.len(),
        output_bytes: out_bytes.len(),
        face_index,
        face_count,
    };
    Ok((out_bytes, meta))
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

    let owned_buf: Vec<u8>;
    let slab_ref;
    let input: &[u8] = match source {
        JobInput::Slab(s) => {
            if s.len() > MAX_FONT_INPUT_BYTES {
                return (
                    JobResult::error(
                        "invalid_request",
                        true,
                        format!("font input exceeds {} byte cap", MAX_FONT_INPUT_BYTES),
                    ),
                    None,
                );
            }
            slab_ref = s;
            slab_ref.as_slice()
        }
        JobInput::File(mut reader) => {
            let mut buf = if let Ok(meta) = reader.metadata() {
                if meta.is_file() {
                    let file_len = meta.len() as usize;
                    if file_len > MAX_FONT_INPUT_BYTES {
                        return (
                            JobResult::error(
                                "invalid_request",
                                true,
                                format!("font input exceeds {} byte cap", MAX_FONT_INPUT_BYTES),
                            ),
                            None,
                        );
                    }
                    Vec::with_capacity(file_len)
                } else {
                    Vec::new()
                }
            } else {
                Vec::new()
            };
            let mut limited = Read::by_ref(&mut reader).take((MAX_FONT_INPUT_BYTES + 1) as u64);
            if let Err(e) = limited.read_to_end(&mut buf) {
                return (
                    JobResult::error("io_error", true, format!("read font input failed: {}", e)),
                    None,
                );
            }
            if buf.len() > MAX_FONT_INPUT_BYTES {
                return (
                    JobResult::error(
                        "invalid_request",
                        true,
                        format!("font input exceeds {} byte cap", MAX_FONT_INPUT_BYTES),
                    ),
                    None,
                );
            }
            owned_buf = buf;
            &owned_buf
        }
    };
    if cancel.is_canceled() {
        return (JobResult::canceled(0), None);
    }

    let want_woff2 = !spec.output_format.eq_ignore_ascii_case("sfnt")
        && !spec.output_format.eq_ignore_ascii_case("ttf")
        && !spec.output_format.eq_ignore_ascii_case("otf");

    match subset_font_bytes(input, spec.face_index, &spec.codepoints, want_woff2) {
        Ok((bytes, meta)) => {
            if cancel.is_canceled() {
                return (JobResult::canceled(0), None);
            }
            if let Err(e) = out_file.write_all(&bytes) {
                return (
                    JobResult::error("io_error", true, format!("write subset font failed: {}", e)),
                    None,
                );
            }
            let _ = out_file.flush();
            let val = serde_json::to_value(meta).ok();
            (JobResult::success(1), val)
        }
        Err(msg) => (JobResult::error("subset_failed", true, msg), None),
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

    #[cfg(has_harfbuzz_subset)]
    #[test]
    fn subset_real_system_font_shrinks_and_emits_woff2() {
        let candidates = [
            "/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf",
            "/usr/share/fonts/truetype/liberation/LiberationSans-Regular.ttf",
            "/usr/share/fonts/truetype/noto/NotoSans-Regular.ttf",
        ];
        let Some(font_path) = candidates
            .iter()
            .find(|p| std::path::Path::new(p).exists())
        else {
            // Skip gracefully if container has no system TTF installed.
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
}
