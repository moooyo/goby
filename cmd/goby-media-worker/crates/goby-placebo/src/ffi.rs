#![allow(
    non_camel_case_types,
    non_snake_case,
    non_upper_case_globals,
    dead_code,
    clippy::all
)]

include!(concat!(env!("OUT_DIR"), "/placebo_bindings.rs"));

use std::ffi::CStr;

/// Returns the compile-time `PL_API_VER` from the linked `libplacebo` headers.
pub fn api_version() -> i32 {
    unsafe { goby_pl_api_ver() }
}

/// Returns the runtime `pl_version()` string reported by `libplacebo`.
pub fn version_string() -> String {
    unsafe {
        let ptr = goby_pl_version();
        if ptr.is_null() {
            return "unknown".to_string();
        }
        CStr::from_ptr(ptr).to_string_lossy().into_owned()
    }
}

/// Reports whether the linked `libplacebo` library was built with Vulkan support.
pub fn has_vulkan() -> bool {
    unsafe { goby_pl_has_vulkan() != 0 }
}

/// Reports whether `goby-placebo` was built with VA-API DMA-BUF zero-copy interop.
pub fn has_vaapi() -> bool {
    unsafe { goby_pl_has_vaapi() != 0 }
}

/// Reports whether `goby-placebo` was built with direct `libass` GPU subtitle support.
pub fn has_libass() -> bool {
    unsafe { goby_pl_has_libass() != 0 }
}
