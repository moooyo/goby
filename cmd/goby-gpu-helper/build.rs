use std::env;
use std::path::PathBuf;
use std::process::Command;

const LIBAV_PKGS: &[&str] = &[
    "libavformat",
    "libavcodec",
    "libavfilter",
    "libavutil",
    "libswresample",
];

fn run_pkg_config(flag: &str, pkgs: &[&str]) -> Vec<String> {
    let output = Command::new("pkg-config")
        .arg(flag)
        .args(pkgs)
        .output()
        .expect("failed to execute pkg-config; ensure pkg-config and required -dev packages are installed");
    if !output.status.success() {
        panic!(
            "pkg-config {} {:?} failed: {}",
            flag,
            pkgs,
            String::from_utf8_lossy(&output.stderr)
        );
    }
    String::from_utf8(output.stdout)
        .expect("pkg-config output was not valid UTF-8")
        .split_whitespace()
        .map(str::to_owned)
        .collect()
}

fn try_pkg_config_exists(pkg: &str) -> bool {
    Command::new("pkg-config")
        .args(["--exists", pkg])
        .status()
        .map(|s| s.success())
        .unwrap_or(false)
}

fn emit_link_flags(libs: &[String]) {
    for flag in libs {
        if let Some(lib) = flag.strip_prefix("-l") {
            println!("cargo:rustc-link-lib={}", lib);
        } else if let Some(dir) = flag.strip_prefix("-L") {
            println!("cargo:rustc-link-search=native={}", dir);
        }
    }
}

fn main() {
    println!("cargo:rerun-if-changed=wrapper.h");
    println!("cargo:rerun-if-changed=ffi_shims.h");
    println!("cargo:rerun-if-changed=ffi_shims.c");
    println!("cargo:rerun-if-changed=font_shims.c");
    println!("cargo:rerun-if-changed=woff2_shim.cpp");
    println!("cargo:rustc-check-cfg=cfg(has_harfbuzz_subset)");
    println!("cargo:rustc-check-cfg=cfg(has_woff2enc)");

    let out_dir = PathBuf::from(env::var("OUT_DIR").expect("OUT_DIR not set"));
    let cflags = run_pkg_config("--cflags", LIBAV_PKGS);
    let libs = run_pkg_config("--libs", LIBAV_PKGS);

    // 1. Compile tiny C11 ABI shims (AVERROR/MKTAG macros, FFmpeg 6/7 API shims, SIGPIPE/poll).
    let shim_obj = out_dir.join("ffi_shims.o");
    let shim_lib = out_dir.join("libffi_shims.a");
    let cc = env::var("CC").unwrap_or_else(|_| "clang".to_string());
    let cc_status = Command::new(&cc)
        .args(["-O2", "-std=c11", "-Wall", "-Wextra", "-Werror", "-fPIC", "-c", "ffi_shims.c", "-o"])
        .arg(&shim_obj)
        .args(&cflags)
        .status()
        .unwrap_or_else(|e| panic!("failed to invoke C compiler '{}': {}", cc, e));
    assert!(cc_status.success(), "compiling ffi_shims.c failed");

    let ar_status = Command::new("ar")
        .args(["rcs"])
        .arg(&shim_lib)
        .arg(&shim_obj)
        .status()
        .expect("failed to invoke ar");
    assert!(ar_status.success(), "archiving libffi_shims.a failed");

    // Link static ffi_shims BEFORE libav shared libraries so GNU ld resolves libav symbols cleanly.
    println!("cargo:rustc-link-search=native={}", out_dir.display());
    println!("cargo:rustc-link-lib=static=ffi_shims");
    emit_link_flags(&libs);

    // 2. Optional HarfBuzz subsetter shim (enabled whenever libharfbuzz-dev / harfbuzz-subset is installed).
    if try_pkg_config_exists("harfbuzz-subset") {
        let hb_cflags = run_pkg_config("--cflags", &["harfbuzz-subset"]);
        let hb_libs = run_pkg_config("--libs", &["harfbuzz-subset"]);
        let font_obj = out_dir.join("font_shims.o");
        let font_lib = out_dir.join("libfont_shims.a");
        let st = Command::new(&cc)
            .args(["-O2", "-std=c11", "-Wall", "-Wextra", "-Werror", "-fPIC", "-c", "font_shims.c", "-o"])
            .arg(&font_obj)
            .args(&hb_cflags)
            .status()
            .unwrap_or_else(|e| panic!("failed to invoke C compiler '{}' for font_shims.c: {}", cc, e));
        assert!(st.success(), "compiling font_shims.c failed");

        let ar_st = Command::new("ar")
            .args(["rcs"])
            .arg(&font_lib)
            .arg(&font_obj)
            .status()
            .expect("failed to invoke ar for font_shims");
        assert!(ar_st.success(), "archiving libfont_shims.a failed");

        println!("cargo:rustc-cfg=has_harfbuzz_subset");
        println!("cargo:rustc-link-lib=static=font_shims");
        emit_link_flags(&hb_libs);
    }

    // 3. Optional WOFF2 encoder shim (enabled whenever libwoff-dev / libwoff2enc is installed).
    if try_pkg_config_exists("libwoff2enc") {
        let woff_cflags = run_pkg_config("--cflags", &["libwoff2enc"]);
        let woff_libs = run_pkg_config("--libs", &["libwoff2enc"]);
        let woff_obj = out_dir.join("woff2_shim.o");
        let woff_lib = out_dir.join("libwoff2_shim.a");
        let cxx = env::var("CXX").unwrap_or_else(|_| "clang++".to_string());
        let st = Command::new(&cxx)
            .args(["-O2", "-std=c++17", "-Wall", "-Wextra", "-Werror", "-fPIC", "-c", "woff2_shim.cpp", "-o"])
            .arg(&woff_obj)
            .args(&woff_cflags)
            .status()
            .unwrap_or_else(|e| panic!("failed to invoke C++ compiler '{}' for woff2_shim.cpp: {}", cxx, e));
        assert!(st.success(), "compiling woff2_shim.cpp failed");

        let ar_st = Command::new("ar")
            .args(["rcs"])
            .arg(&woff_lib)
            .arg(&woff_obj)
            .status()
            .expect("failed to invoke ar for woff2_shim");
        assert!(ar_st.success(), "archiving libwoff2_shim.a failed");

        println!("cargo:rustc-cfg=has_woff2enc");
        println!("cargo:rustc-link-lib=static=woff2_shim");
        emit_link_flags(&woff_libs);
        if cfg!(target_os = "macos") {
            println!("cargo:rustc-link-lib=c++");
        } else {
            println!("cargo:rustc-link-lib=stdc++");
        }
    }

    // 4. Generate targeted libav + ffi_shims bindings via bindgen CLI.
    let bindings_path = out_dir.join("libav_bindings.rs");
    let bindgen_bin = env::var("BINDGEN_BIN").unwrap_or_else(|_| "bindgen".to_string());
    let bindgen_status = Command::new(&bindgen_bin)
        .arg("wrapper.h")
        .arg("--output")
        .arg(&bindings_path)
        .arg("--no-doc-comments")
        .arg("--no-layout-tests")
        .arg("--no-prepend-enum-name")
        .arg("--default-enum-style=consts")
        .args(["--allowlist-function", "av_.*|avcodec_.*|avformat_.*|avio_.*|avfilter_.*|swr_.*|goby_.*"])
        .args(["--allowlist-type", "AV.*|SwrContext"])
        .args(["--allowlist-var", "AV_.*|AVFMT_.*|AVCODEC_.*|AVMEDIA_.*|AVCOL_.*|AVSEEK_.*"])
        .arg("--")
        .args(&cflags)
        .status()
        .unwrap_or_else(|e| panic!("failed to invoke bindgen CLI '{}': {}", bindgen_bin, e));
    assert!(bindgen_status.success(), "bindgen failed to generate libav bindings");
}
