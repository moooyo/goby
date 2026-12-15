use std::env;
use std::path::PathBuf;
use std::process::Command;

const LIBAV_PKGS: &[&str] = &[
    "libavformat",
    "libavcodec",
    "libavfilter",
    "libavutil",
    "libswresample",
    "libswscale",
];

fn run_pkg_config(flag: &str, pkgs: &[&str]) -> Vec<String> {
    let output = Command::new("pkg-config")
        .arg(flag)
        .args(pkgs)
        .output()
        .expect(
            "failed to execute pkg-config; ensure pkg-config and required -dev packages are installed",
        );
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

    let out_dir = PathBuf::from(env::var("OUT_DIR").expect("OUT_DIR not set"));
    let cflags = run_pkg_config("--cflags", LIBAV_PKGS);
    let libs = run_pkg_config("--libs", LIBAV_PKGS);

    // 1. Compile tiny C11 ABI shims (AVERROR/MKTAG macros, FFmpeg 6/7 API shims).
    let shim_obj = out_dir.join("ffi_shims.o");
    let shim_lib = out_dir.join("libffi_shims.a");
    let cc = env::var("CC").unwrap_or_else(|_| "clang".to_string());
    let cc_status = Command::new(&cc)
        .args([
            "-O2",
            "-std=c11",
            "-Wall",
            "-Wextra",
            "-Werror",
            "-fPIC",
            "-c",
            "ffi_shims.c",
            "-o",
        ])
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

    // 2. Generate targeted libav + ffi_shims bindings via bindgen CLI.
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
        .args([
            "--allowlist-function",
            "av_.*|avcodec_.*|avformat_.*|avio_.*|avfilter_.*|swr_.*|sws_.*|goby_.*",
        ])
        .args(["--allowlist-type", "AV.*|SwrContext|SwsContext"])
        .args([
            "--allowlist-var",
            "AV_.*|AVFMT_.*|AVCODEC_.*|AVMEDIA_.*|AVCOL_.*|AVSEEK_.*|SWS_.*",
        ])
        .arg("--")
        .args(&cflags)
        .status()
        .unwrap_or_else(|e| panic!("failed to invoke bindgen CLI '{}': {}", bindgen_bin, e));
    assert!(
        bindgen_status.success(),
        "bindgen failed to generate libav bindings"
    );
}
