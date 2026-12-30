use std::ffi::{c_char, CStr};
use std::ptr;

use goby_libav::{ffi, to_cstring};

pub mod analyze_timeline;
pub mod analyze_video;
pub mod bif;
pub mod capture_poster;
pub mod demux_cache;
pub mod detect_markers;
pub mod extract_subs;
pub mod http_range;
pub mod imaging;
pub mod mkv_demux;
pub mod mp4_demux;
pub mod preview_clip;
pub mod probe;
pub mod remux;
pub mod sub_format;

/// Safely converts a nullable C string pointer into an owned UTF-8 `String`.
pub(crate) unsafe fn cstr_to_string(ptr: *const c_char) -> String {
    if ptr.is_null() {
        return String::new();
    }
    CStr::from_ptr(ptr).to_string_lossy().into_owned()
}

/// Reads and trims a string metadata entry from an `AVDictionary`, returning an
/// empty `String` when absent or null.
pub(crate) unsafe fn dict_get_string(dict: *const ffi::AVDictionary, key: &str) -> String {
    if dict.is_null() {
        return String::new();
    }
    let Some(ckey) = to_cstring(key) else {
        return String::new();
    };
    let entry = ffi::av_dict_get(dict, ckey.as_ptr(), ptr::null(), 0);
    if entry.is_null() || (*entry).value.is_null() {
        return String::new();
    }
    cstr_to_string((*entry).value).trim().to_string()
}
