use std::env;
use std::path::PathBuf;
use std::process::Command;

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
    println!("cargo:rerun-if-changed=build.rs");
    println!("cargo:rerun-if-changed=font_shims.c");
    println!("cargo:rerun-if-changed=woff2_shim.cpp");
    println!("cargo:rerun-if-env-changed=GOBY_REQUIRE_ALL_NATIVE_DEPS");
    println!("cargo:rustc-check-cfg=cfg(has_harfbuzz_subset)");
    println!("cargo:rustc-check-cfg=cfg(has_woff2enc)");

    let require_all = env::var("GOBY_REQUIRE_ALL_NATIVE_DEPS").as_deref() == Ok("1");
    let out_dir = PathBuf::from(env::var("OUT_DIR").expect("OUT_DIR not set"));
    let cc = env::var("CC").unwrap_or_else(|_| "clang".to_string());
    let mut emitted_out_search = false;

    // 1. Optional HarfBuzz subsetter shim (enabled whenever libharfbuzz-dev / harfbuzz-subset is installed).
    if try_pkg_config_exists("harfbuzz-subset") {
        let hb_cflags = run_pkg_config("--cflags", &["harfbuzz-subset"]);
        let hb_libs = run_pkg_config("--libs", &["harfbuzz-subset"]);
        let font_obj = out_dir.join("font_shims.o");
        let font_lib = out_dir.join("libfont_shims.a");
        let st = Command::new(&cc)
            .args([
                "-O2",
                "-std=c11",
                "-Wall",
                "-Wextra",
                "-Werror",
                "-fPIC",
                "-c",
                "font_shims.c",
                "-o",
            ])
            .arg(&font_obj)
            .args(&hb_cflags)
            .status()
            .unwrap_or_else(|e| {
                panic!(
                    "failed to invoke C compiler '{}' for font_shims.c: {}",
                    cc, e
                )
            });
        assert!(st.success(), "compiling font_shims.c failed");

        let ar_st = Command::new("ar")
            .args(["rcs"])
            .arg(&font_lib)
            .arg(&font_obj)
            .status()
            .expect("failed to invoke ar for font_shims");
        assert!(ar_st.success(), "archiving libfont_shims.a failed");

        println!("cargo:rustc-link-search=native={}", out_dir.display());
        emitted_out_search = true;
        println!("cargo:rustc-cfg=has_harfbuzz_subset");
        println!("cargo:rustc-link-lib=static=font_shims");
        emit_link_flags(&hb_libs);
    } else if require_all {
        panic!(
            "GOBY_REQUIRE_ALL_NATIVE_DEPS=1 is set, but pkg-config could not locate required native dependency 'harfbuzz-subset' (install libharfbuzz-dev)"
        );
    }

    // 2. Optional WOFF2 encoder shim (enabled whenever libwoff-dev / libwoff2enc is installed).
    if try_pkg_config_exists("libwoff2enc") {
        let woff_cflags = run_pkg_config("--cflags", &["libwoff2enc"]);
        let woff_libs = run_pkg_config("--libs", &["libwoff2enc"]);
        let woff_obj = out_dir.join("woff2_shim.o");
        let woff_lib = out_dir.join("libwoff2_shim.a");
        let cxx = env::var("CXX").unwrap_or_else(|_| "clang++".to_string());
        let st = Command::new(&cxx)
            .args([
                "-O2",
                "-std=c++17",
                "-Wall",
                "-Wextra",
                "-Werror",
                "-fPIC",
                "-c",
                "woff2_shim.cpp",
                "-o",
            ])
            .arg(&woff_obj)
            .args(&woff_cflags)
            .status()
            .unwrap_or_else(|e| {
                panic!(
                    "failed to invoke C++ compiler '{}' for woff2_shim.cpp: {}",
                    cxx, e
                )
            });
        assert!(st.success(), "compiling woff2_shim.cpp failed");

        let ar_st = Command::new("ar")
            .args(["rcs"])
            .arg(&woff_lib)
            .arg(&woff_obj)
            .status()
            .expect("failed to invoke ar for woff2_shim");
        assert!(ar_st.success(), "archiving libwoff2_shim.a failed");

        if !emitted_out_search {
            println!("cargo:rustc-link-search=native={}", out_dir.display());
        }
        println!("cargo:rustc-cfg=has_woff2enc");
        println!("cargo:rustc-link-lib=static=woff2_shim");
        emit_link_flags(&woff_libs);
        if cfg!(target_os = "macos") {
            println!("cargo:rustc-link-lib=c++");
        } else {
            println!("cargo:rustc-link-lib=stdc++");
        }
    } else if require_all {
        panic!(
            "GOBY_REQUIRE_ALL_NATIVE_DEPS=1 is set, but pkg-config could not locate required native dependency 'libwoff2enc' (install libwoff-dev)"
        );
    }
}
