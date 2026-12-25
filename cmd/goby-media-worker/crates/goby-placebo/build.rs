use std::env;
use std::path::PathBuf;
use std::process::Command;

const PLACEBO_PKGS: &[&str] = &["libplacebo", "libavutil"];
const VAAPI_PKGS: &[&str] = &["libva", "libdrm"];

fn run_pkg_config(flag: &str, pkgs: &[&str]) -> Vec<String> {
    let output = Command::new("pkg-config")
        .arg(flag)
        .args(pkgs)
        .output()
        .expect(
            "failed to execute pkg-config; ensure pkg-config, libplacebo-dev, and libavutil-dev are installed",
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

fn try_pkg_config(flag: &str, pkgs: &[&str]) -> Option<Vec<String>> {
    let output = Command::new("pkg-config")
        .arg(flag)
        .args(pkgs)
        .output()
        .ok()?;
    if !output.status.success() {
        return None;
    }
    let stdout = String::from_utf8(output.stdout).ok()?;
    Some(stdout.split_whitespace().map(str::to_owned).collect())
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
    println!("cargo:rerun-if-changed=build.rs");
    println!("cargo:rerun-if-changed=wrapper.h");
    println!("cargo:rerun-if-changed=placebo_shims.h");
    println!("cargo:rerun-if-changed=placebo_shims.c");
    println!("cargo:rerun-if-env-changed=GOBY_REQUIRE_ALL_NATIVE_DEPS");

    let require_all = env::var("GOBY_REQUIRE_ALL_NATIVE_DEPS").as_deref() == Ok("1");
    let target_is_linux = env::var("CARGO_CFG_TARGET_OS").as_deref() == Ok("linux");
    let out_dir = PathBuf::from(env::var("OUT_DIR").expect("OUT_DIR not set"));
    let mut cflags = run_pkg_config("--cflags", PLACEBO_PKGS);
    let mut libs = run_pkg_config("--libs", PLACEBO_PKGS);

    if let (Some(va_cflags), Some(va_libs)) = (
        try_pkg_config("--cflags", VAAPI_PKGS),
        try_pkg_config("--libs", VAAPI_PKGS),
    ) {
        cflags.extend(va_cflags);
        cflags.push("-DGOBY_PL_HAVE_VAAPI=1".to_string());
        libs.extend(va_libs);
    } else if require_all && target_is_linux {
        panic!(
            "GOBY_REQUIRE_ALL_NATIVE_DEPS=1 is set on Linux, but pkg-config could not locate required native dependencies {:?} (install libva-dev and libdrm-dev)",
            VAAPI_PKGS
        );
    } else {
        cflags.push("-DGOBY_PL_HAVE_VAAPI=0".to_string());
    }

    // 1. Compile C11 libplacebo + libav interop shims (PL_LIBAV_IMPLEMENTATION).
    let shim_obj = out_dir.join("placebo_shims.o");
    let shim_lib = out_dir.join("libplacebo_shims.a");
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
            "placebo_shims.c",
            "-o",
        ])
        .arg(&shim_obj)
        .args(&cflags)
        .status()
        .unwrap_or_else(|e| panic!("failed to invoke C compiler '{}': {}", cc, e));
    assert!(cc_status.success(), "compiling placebo_shims.c failed");

    let ar_status = Command::new("ar")
        .args(["rcs"])
        .arg(&shim_lib)
        .arg(&shim_obj)
        .status()
        .expect("failed to invoke ar");
    assert!(ar_status.success(), "archiving libplacebo_shims.a failed");

    // Link static placebo_shims BEFORE shared libraries so GNU ld resolves symbols cleanly.
    println!("cargo:rustc-link-search=native={}", out_dir.display());
    println!("cargo:rustc-link-lib=static=placebo_shims");
    emit_link_flags(&libs);

    // 2. Generate targeted libplacebo + placebo_shims bindings via bindgen CLI.
    let bindings_path = out_dir.join("placebo_bindings.rs");
    let bindgen_bin = env::var("BINDGEN_BIN").unwrap_or_else(|_| "bindgen".to_string());
    let bindgen_status = Command::new(&bindgen_bin)
        .arg("wrapper.h")
        .arg("--output")
        .arg(&bindings_path)
        .arg("--no-doc-comments")
        .arg("--no-layout-tests")
        .arg("--no-prepend-enum-name")
        .arg("--default-enum-style=consts")
        .args(["--allowlist-function", "pl_.*|goby_pl_.*"])
        .args(["--allowlist-type", "pl_.*|goby_pl_.*"])
        .args(["--allowlist-var", "PL_.*|GOBY_PL_.*|GOBY_VK_.*"])
        .arg("--")
        .args(&cflags)
        .status()
        .unwrap_or_else(|e| panic!("failed to invoke bindgen CLI '{}': {}", bindgen_bin, e));
    assert!(
        bindgen_status.success(),
        "bindgen failed to generate libplacebo bindings"
    );
}
