use std::env;
use std::path::PathBuf;
use std::process::Command;

const AVUTIL_PKGS: &[&str] = &["libavutil"];
const LIBASS_PKGS: &[&str] = &["libass"];

fn run_pkg_config(flag: &str, pkgs: &[&str]) -> Vec<String> {
    let output = Command::new("pkg-config")
        .arg(flag)
        .args(pkgs)
        .output()
        .expect("failed to execute pkg-config; ensure pkg-config and libavutil-dev are installed");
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
    println!("cargo:rerun-if-changed=ass_shims.h");
    println!("cargo:rerun-if-changed=ass_shims.c");

    let out_dir = PathBuf::from(env::var("OUT_DIR").expect("OUT_DIR not set"));
    let mut cflags = run_pkg_config("--cflags", AVUTIL_PKGS);
    let mut libs = run_pkg_config("--libs", AVUTIL_PKGS);

    if let (Some(ass_cflags), Some(ass_libs)) = (
        try_pkg_config("--cflags", LIBASS_PKGS),
        try_pkg_config("--libs", LIBASS_PKGS),
    ) {
        cflags.extend(ass_cflags);
        cflags.push("-DGOBY_SUB_HAVE_LIBASS=1".to_string());
        libs.extend(ass_libs);
    } else {
        cflags.push("-DGOBY_SUB_HAVE_LIBASS=0".to_string());
    }

    let shim_obj = out_dir.join("ass_shims.o");
    let shim_lib = out_dir.join("libgoby_ass_shims.a");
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
            "ass_shims.c",
            "-o",
        ])
        .arg(&shim_obj)
        .args(&cflags)
        .status()
        .unwrap_or_else(|e| panic!("failed to invoke C compiler '{}': {}", cc, e));
    assert!(cc_status.success(), "compiling ass_shims.c failed");

    let ar_status = Command::new("ar")
        .args(["rcs"])
        .arg(&shim_lib)
        .arg(&shim_obj)
        .status()
        .expect("failed to invoke ar");
    assert!(ar_status.success(), "archiving libgoby_ass_shims.a failed");

    println!("cargo:rustc-link-search=native={}", out_dir.display());
    println!("cargo:rustc-link-lib=static=goby_ass_shims");
    emit_link_flags(&libs);

    let bindings_path = out_dir.join("ass_bindings.rs");
    let bindgen_bin = env::var("BINDGEN_BIN").unwrap_or_else(|_| "bindgen".to_string());
    let bindgen_status = Command::new(&bindgen_bin)
        .arg("ass_shims.h")
        .arg("--output")
        .arg(&bindings_path)
        .arg("--no-doc-comments")
        .arg("--no-layout-tests")
        .arg("--no-prepend-enum-name")
        .arg("--default-enum-style=consts")
        .args(["--allowlist-function", "goby_ass_.*"])
        .args(["--allowlist-type", "goby_ass_.*"])
        .arg("--")
        .args(&cflags)
        .status()
        .unwrap_or_else(|e| panic!("failed to invoke bindgen CLI '{}': {}", bindgen_bin, e));
    assert!(
        bindgen_status.success(),
        "bindgen failed to generate goby-sub-render bindings"
    );
}
