use std::ffi::c_int;
use std::path::Path;

use goby_helper_wire::HelloPayload;
use goby_libav::{ffi, libav_version_string, to_cstring, AvDict, AvFrame};

use crate::hw_device::PersistentHwState;

#[derive(Debug, Clone, Default, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
pub struct ProbeCodecCap {
    pub codec: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub profiles: Vec<String>,
    pub max_bit_depth: i32,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub chroma: Vec<String>,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
pub struct ProbeFilterCap {
    #[serde(default)]
    pub scale_vaapi: bool,
    #[serde(default)]
    pub vulkan_libplacebo: bool,
    #[serde(default)]
    pub vulkan_yadif: bool,
    #[serde(default)]
    pub scale_cuda: bool,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
pub struct HardwareProbeOutput {
    pub backend: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub device_path: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub vendor: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub decode: Vec<ProbeCodecCap>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub encode: Vec<ProbeCodecCap>,
    #[serde(default)]
    pub filters: ProbeFilterCap,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub software_encoders: Vec<String>,
}

const HW_PROBE_CACHE_SCHEMA_VERSION: u32 = 1;

#[derive(Debug, Clone, serde::Serialize, serde::Deserialize)]
struct CachedHardwareProbe {
    schema_version: u32,
    fingerprint: String,
    output: HardwareProbeOutput,
}

fn has_av_encoder(name: &str) -> bool {
    let Some(c) = to_cstring(name) else {
        return false;
    };
    unsafe { !ffi::avcodec_find_encoder_by_name(c.as_ptr()).is_null() }
}

pub fn probe_software_video_encoders() -> Vec<String> {
    let mut out = Vec::new();
    if has_av_encoder("libx264") {
        out.push("h264".to_string());
    }
    if has_av_encoder("libx265") {
        out.push("hevc".to_string());
    }
    if has_av_encoder("libsvtav1") || has_av_encoder("libaom-av1") {
        out.push("av1".to_string());
    }
    out
}

/// Reads PCI vendor and device IDs from `/sys/class/drm/<render>/device/{vendor,device}`.
pub fn read_drm_pci_ids(device_path: &str) -> (String, String) {
    if device_path.is_empty() {
        return (String::new(), String::new());
    }
    let Some(base) = Path::new(device_path).file_name().and_then(|s| s.to_str()) else {
        return (String::new(), String::new());
    };
    let vendor = std::fs::read_to_string(format!("/sys/class/drm/{}/device/vendor", base))
        .map(|s| s.trim().to_ascii_lowercase())
        .unwrap_or_default();
    let device = std::fs::read_to_string(format!("/sys/class/drm/{}/device/device", base))
        .map(|s| s.trim().to_ascii_lowercase())
        .unwrap_or_default();
    (vendor, device)
}

pub(crate) fn read_driver_version_hint(vendor_id: &str, backend: &str) -> String {
    let candidates: &[&str] = if backend.eq_ignore_ascii_case("nvenc")
        || backend.eq_ignore_ascii_case("cuda")
        || vendor_id == "0x10de"
    {
        &["/proc/driver/nvidia/version"]
    } else if vendor_id == "0x1002" {
        &["/sys/module/amdgpu/version"]
    } else if vendor_id == "0x8086" || backend.eq_ignore_ascii_case("qsv") {
        &["/sys/module/xe/version", "/sys/module/i915/version"]
    } else {
        &[]
    };
    for path in candidates {
        if let Ok(raw) = std::fs::read_to_string(path) {
            if let Some(first_line) = raw.lines().next() {
                let trimmed = first_line.trim();
                if !trimmed.is_empty() {
                    return trimmed.to_string();
                }
            }
        }
    }
    String::new()
}

/// Returns true for AMD PCI device IDs with known Mesa radeonsi / RADV quirks.
pub fn is_known_bad_amd_vaapi_quirk(vendor_id: &str, device_id: &str) -> bool {
    if !vendor_id.eq_ignore_ascii_case("0x1002") {
        return false;
    }
    matches!(
        device_id.trim().to_ascii_lowercase().as_str(),
        "0x150e" | "0x1586"
    )
}

/// Computes a deterministic, filesystem-safe quirk-cache fingerprint using 64-bit FNV-1a.
pub fn hw_probe_fingerprint(
    backend: &str,
    device_path: &str,
    vendor_id: &str,
    device_id: &str,
    driver_ver: &str,
    libav_ver: &str,
) -> String {
    let mut hash: u64 = 0xcbf29ce484222325;
    let feed = |h: &mut u64, s: &str| {
        for &b in s.as_bytes() {
            *h ^= u64::from(b);
            *h = h.wrapping_mul(0x100000001b3);
        }
        *h ^= u64::from(b'|');
        *h = h.wrapping_mul(0x100000001b3);
    };
    let clean_backend: String = backend
        .chars()
        .filter(|c| c.is_ascii_alphanumeric() || *c == '_' || *c == '-')
        .collect();
    feed(&mut hash, &clean_backend);
    feed(&mut hash, device_path);
    feed(&mut hash, vendor_id);
    feed(&mut hash, device_id);
    feed(&mut hash, driver_ver);
    feed(&mut hash, libav_ver);
    format!(
        "{}-{:016x}",
        if clean_backend.is_empty() {
            "hw"
        } else {
            clean_backend.as_str()
        },
        hash
    )
}

fn hw_probe_cache_file(cache_dir: &Path, fingerprint: &str) -> std::path::PathBuf {
    cache_dir.join(format!("hwprobe.{}.json", fingerprint))
}

fn load_cached_hw_probe(cache_dir: &Path, fingerprint: &str) -> Option<HardwareProbeOutput> {
    let path = hw_probe_cache_file(cache_dir, fingerprint);
    let raw = std::fs::read(&path).ok()?;
    let cached: CachedHardwareProbe = goby_helper_wire::wire::from_json_slice(&raw).ok()?;
    if cached.schema_version != HW_PROBE_CACHE_SCHEMA_VERSION || cached.fingerprint != fingerprint {
        return None;
    }
    Some(cached.output)
}

fn save_cached_hw_probe(cache_dir: &Path, fingerprint: &str, output: &HardwareProbeOutput) {
    if std::fs::create_dir_all(cache_dir).is_err() {
        return;
    }
    let payload = CachedHardwareProbe {
        schema_version: HW_PROBE_CACHE_SCHEMA_VERSION,
        fingerprint: fingerprint.to_string(),
        output: output.clone(),
    };
    let Ok(bytes) = goby_helper_wire::wire::to_json_vec(&payload) else {
        return;
    };
    let target = hw_probe_cache_file(cache_dir, fingerprint);
    let tmp = cache_dir.join(format!(
        "hwprobe.{}.tmp.{}",
        fingerprint,
        std::process::id()
    ));
    if std::fs::write(&tmp, &bytes).is_err() {
        let _ = std::fs::remove_file(&tmp);
        return;
    }
    if std::fs::rename(&tmp, &target).is_err() {
        let _ = std::fs::remove_file(&tmp);
    }
}

fn detect_gpu_vendor_sysfs(backend: &str, device_path: &str) -> String {
    if backend.eq_ignore_ascii_case("nvenc") || backend.eq_ignore_ascii_case("cuda") {
        return "nvidia".to_string();
    }
    let (vendor_id, _) = read_drm_pci_ids(device_path);
    match vendor_id.as_str() {
        "0x1002" => return "amd".to_string(),
        "0x8086" => return "intel".to_string(),
        "0x10de" => return "nvidia".to_string(),
        _ => {}
    }
    if backend.eq_ignore_ascii_case("qsv") {
        return "intel".to_string();
    }
    "unknown".to_string()
}

fn hw_encoder_name(backend: &str, codec: &str) -> Option<&'static str> {
    match (backend, codec) {
        ("vaapi", "h264") => Some("h264_vaapi"),
        ("vaapi", "hevc") => Some("hevc_vaapi"),
        ("vaapi", "av1") => Some("av1_vaapi"),
        ("nvenc" | "cuda", "h264") => Some("h264_nvenc"),
        ("nvenc" | "cuda", "hevc") => Some("hevc_nvenc"),
        ("nvenc" | "cuda", "av1") => Some("av1_nvenc"),
        ("qsv", "h264") => Some("h264_qsv"),
        ("qsv", "hevc") => Some("hevc_qsv"),
        ("qsv", "av1") => Some("av1_qsv"),
        ("videotoolbox", "h264") => Some("h264_videotoolbox"),
        ("videotoolbox", "hevc") => Some("hevc_videotoolbox"),
        ("vulkan", "h264") => Some("h264_vulkan"),
        ("vulkan", "hevc") => Some("hevc_vulkan"),
        ("vulkan", "av1") => Some("av1_vulkan"),
        _ => None,
    }
}

fn micro_probe_hw_encoder(
    hw: &PersistentHwState,
    enc_name: &str,
    sw_fmt: ffi::AVPixelFormat,
) -> bool {
    micro_probe_hw_encoder_with_opt(hw, enc_name, sw_fmt, None)
}

pub(crate) fn micro_probe_hw_encoder_with_opt(
    hw: &PersistentHwState,
    enc_name: &str,
    sw_fmt: ffi::AVPixelFormat,
    extra_opt: Option<(&str, &str)>,
) -> bool {
    let Some(c_name) = to_cstring(enc_name) else {
        return false;
    };
    let enc = unsafe { ffi::avcodec_find_encoder_by_name(c_name.as_ptr()) };
    if enc.is_null() {
        return false;
    }
    let ctx = unsafe { ffi::avcodec_alloc_context3(enc) };
    if ctx.is_null() {
        return false;
    }
    let mut opts = AvDict::new();
    if hw.hw_device_type == ffi::AV_HWDEVICE_TYPE_VULKAN {
        opts.set("idr_interval", "0");
        opts.set("rc_mode", "auto");
    }
    if let Some((k, v)) = extra_opt {
        opts.set(k, v);
    }
    let ok = unsafe {
        (*ctx).width = 256;
        (*ctx).height = 256;
        (*ctx).time_base = ffi::AVRational { num: 1, den: 30 };
        (*ctx).framerate = ffi::AVRational { num: 30, den: 1 };
        (*ctx).gop_size = 30;
        (*ctx).max_b_frames = 0;

        let hw_pix_fmt = match hw.hw_device_type {
            ffi::AV_HWDEVICE_TYPE_VAAPI => ffi::AV_PIX_FMT_VAAPI,
            ffi::AV_HWDEVICE_TYPE_QSV => ffi::AV_PIX_FMT_QSV,
            ffi::AV_HWDEVICE_TYPE_VULKAN => ffi::AV_PIX_FMT_VULKAN,
            _ => sw_fmt,
        };
        (*ctx).pix_fmt = hw_pix_fmt;

        let mut frames_ok = true;
        if hw_pix_fmt == ffi::AV_PIX_FMT_VULKAN {
            if let Some(vk_dev) = hw
                .output_pool_device_ref(goby_placebo::OutputPoolKind::Vulkan)
                .or(hw.hw_device_ctx.as_ref())
            {
                match goby_placebo::OutputSurfacePool::new_vulkan(vk_dev, sw_fmt, 256, 256, 4) {
                    Ok(pool) => {
                        if let Some(fref) = pool.hw_frames_ctx() {
                            (*ctx).hw_frames_ctx = ffi::av_buffer_ref(fref.as_ptr());
                            (*ctx).hw_device_ctx = ffi::av_buffer_ref(vk_dev.as_ptr());
                        } else {
                            frames_ok = false;
                        }
                    }
                    Err(_) => {
                        frames_ok = false;
                    }
                }
            } else {
                frames_ok = false;
            }
        } else if hw_pix_fmt == ffi::AV_PIX_FMT_VAAPI || hw_pix_fmt == ffi::AV_PIX_FMT_QSV {
            if let Some(ref dev) = hw.hw_device_ctx {
                let mut fref = ffi::av_hwframe_ctx_alloc(dev.as_ptr());
                if fref.is_null() {
                    frames_ok = false;
                } else {
                    let fc = (*fref).data as *mut ffi::AVHWFramesContext;
                    (*fc).format = hw_pix_fmt;
                    (*fc).sw_format = sw_fmt;
                    (*fc).width = 256;
                    (*fc).height = 256;
                    (*fc).initial_pool_size = 4;
                    if ffi::av_hwframe_ctx_init(fref) < 0 {
                        ffi::av_buffer_unref(&mut fref);
                        frames_ok = false;
                    } else {
                        (*ctx).hw_frames_ctx = fref;
                    }
                }
            } else {
                frames_ok = false;
            }
        } else if let Some(ref dev) = hw.hw_device_ctx {
            (*ctx).hw_device_ctx = ffi::av_buffer_ref(dev.as_ptr());
        }

        frames_ok && ffi::avcodec_open2(ctx, enc, opts.as_mut_ptr_ptr()) >= 0
    };
    drop(opts);
    unsafe {
        let mut p = ctx;
        ffi::avcodec_free_context(&mut p);
    }
    ok
}

fn codec_supports_hw_decode(codec_id: ffi::AVCodecID, hw_type: ffi::AVHWDeviceType) -> bool {
    let dec = unsafe { ffi::avcodec_find_decoder(codec_id) };
    if dec.is_null() {
        return false;
    }
    let mut i = 0;
    loop {
        let cfg = unsafe { ffi::avcodec_get_hw_config(dec, i) };
        if cfg.is_null() {
            return false;
        }
        let methods = unsafe { (*cfg).methods };
        let dev_type = unsafe { (*cfg).device_type };
        if (methods & (ffi::AV_CODEC_HW_CONFIG_METHOD_HW_DEVICE_CTX as i32)) != 0
            && dev_type == hw_type
        {
            return true;
        }
        i += 1;
    }
}

/// Verifies that the shared `VkDevice` (`pl_vulkan_shared == true`) can allocate
/// an `AV_PIX_FMT_VULKAN` NV12 pool, map & render a 1-frame 64x64 patterned input
/// through `pl_render_image`, and produce non-blank luma output.
fn micro_probe_vulkan_placebo_render(hw: &PersistentHwState) -> bool {
    if !hw.pl_vulkan_shared {
        return false;
    }
    let (Some(ref pl_ctx), Some(ref vk_dev)) = (&hw.pl_ctx, &hw.vulkan_ctx) else {
        return false;
    };
    let Ok(mut pool) =
        goby_placebo::OutputSurfacePool::new_vulkan(vk_dev, ffi::AV_PIX_FMT_NV12, 64, 64, 4)
    else {
        return false;
    };
    let Ok(mut dst) = pool.alloc_frame() else {
        return false;
    };
    let Some(mut src) = AvFrame::alloc() else {
        return false;
    };
    let ok = unsafe {
        let sp = src.as_mut_ptr();
        (*sp).format = ffi::AV_PIX_FMT_NV12 as c_int;
        (*sp).width = 64;
        (*sp).height = 64;
        (*sp).color_primaries = ffi::AVCOL_PRI_BT709;
        (*sp).color_trc = ffi::AVCOL_TRC_BT709;
        (*sp).colorspace = ffi::AVCOL_SPC_BT709;
        (*sp).color_range = ffi::AVCOL_RANGE_MPEG;
        if ffi::av_frame_get_buffer(sp, 32) < 0 {
            return false;
        }
        let y_ls = (*sp).linesize[0] as usize;
        let uv_ls = (*sp).linesize[1] as usize;
        for r in 0..64usize {
            let row = (*sp).data[0].add(r * y_ls);
            for c in 0..64usize {
                *row.add(c) = (32 + ((r * 3 + c * 2) % 180)) as u8;
            }
        }
        for r in 0..32usize {
            let row = (*sp).data[1].add(r * uv_ls);
            for c in 0..64usize {
                *row.add(c) = 128;
            }
        }
        let req = goby_placebo::RenderRequest::default();
        goby_placebo::render_frame_with_overlays_ex(
            pl_ctx,
            src.as_ptr(),
            dst.as_mut_ptr(),
            &req,
            None,
            None,
            false,
        )
        .is_ok()
            && goby_placebo::check_non_blank_luma(dst.as_ptr())
    };
    pl_ctx.flush_cache();
    ok
}

fn vulkan_probe_fingerprint(
    device_path: &str,
    vk_info: &goby_placebo::VulkanDeviceInfo,
    libav_ver: &str,
    allow_sw: bool,
) -> String {
    let vendor_id = format!("0x{:04x}", vk_info.vendor_id);
    let device_id = format!("0x{:04x}", vk_info.device_id);
    let driver_ver = format!("vkdrv-0x{:x}-sw{}", vk_info.driver_version, u8::from(allow_sw));
    hw_probe_fingerprint(
        "vulkan",
        device_path,
        &vendor_id,
        &device_id,
        &driver_ver,
        libav_ver,
    )
}

#[allow(clippy::too_many_arguments)]
fn build_vulkan_probe_output<FDec, FEnc>(
    vk_info: &goby_placebo::VulkanDeviceInfo,
    device_path: &str,
    allow_sw: bool,
    pl_vulkan_shared: bool,
    placebo_vk_render_ok: bool,
    sw_encoders: Vec<String>,
    mut check_av_decode: FDec,
    mut check_av_encode: FEnc,
) -> HardwareProbeOutput
where
    FDec: FnMut(&str) -> bool,
    FEnc: FnMut(&str, ffi::AVPixelFormat) -> bool,
{
    if vk_info.is_software_cpu() && !allow_sw {
        return HardwareProbeOutput {
            backend: "software".to_string(),
            software_encoders: sw_encoders,
            ..Default::default()
        };
    }

    let can_render_vulkan = pl_vulkan_shared && placebo_vk_render_ok;

    let mut encode_caps = Vec::new();
    if can_render_vulkan {
        for codec in ["h264", "hevc", "av1"] {
            if !vk_info.supports_encode(codec) {
                continue;
            }
            let ok8 = check_av_encode(codec, ffi::AV_PIX_FMT_NV12);
            let ok10 = codec != "h264" && check_av_encode(codec, ffi::AV_PIX_FMT_P010LE);
            if ok8 || ok10 {
                encode_caps.push(ProbeCodecCap {
                    codec: codec.to_string(),
                    profiles: Vec::new(),
                    max_bit_depth: if ok10 { 10 } else { 8 },
                    chroma: vec!["420".to_string()],
                });
            }
        }
    }

    let mut decode_caps = Vec::new();
    for &(name, max_depth) in &[("h264", 8), ("hevc", 10), ("av1", 10)] {
        if vk_info.supports_decode(name) && check_av_decode(name) {
            decode_caps.push(ProbeCodecCap {
                codec: name.to_string(),
                profiles: Vec::new(),
                max_bit_depth: max_depth,
                chroma: vec!["420".to_string()],
            });
        }
    }

    // Only report `vulkan` when at least one real Vulkan Video decode or encode
    // capability is verified (so Lavapipe or GPUs without Vulkan Video queues
    // cleanly fall back to software).
    if encode_caps.is_empty() && decode_caps.is_empty() {
        return HardwareProbeOutput {
            backend: "software".to_string(),
            software_encoders: sw_encoders,
            ..Default::default()
        };
    }

    let vk_vendor = vk_info.vendor_name();
    let vendor = if vk_vendor != "unknown" {
        vk_vendor.to_string()
    } else {
        detect_gpu_vendor_sysfs("vulkan", device_path)
    };

    HardwareProbeOutput {
        backend: "vulkan".to_string(),
        device_path: device_path.to_string(),
        vendor,
        decode: decode_caps,
        encode: encode_caps,
        filters: ProbeFilterCap {
            scale_vaapi: false,
            vulkan_libplacebo: can_render_vulkan,
            vulkan_yadif: can_render_vulkan,
            scale_cuda: false,
        },
        software_encoders: sw_encoders,
    }
}

/// Probes local software and hardware video encode/decode/filter capabilities
/// directly via libavcodec/libplacebo/libavutil, caching verified capability/quirk
/// probe results under `GOBY_GPU_CACHE_DIR`.
pub fn probe_hardware_matrix(requested_backend: &str, requested_device: &str) -> HardwareProbeOutput {
    let sw_encoders = probe_software_video_encoders();
    let backend_norm = requested_backend.trim().to_ascii_lowercase();
    if backend_norm.is_empty() || backend_norm == "software" || backend_norm == "cpu" {
        return HardwareProbeOutput {
            backend: "software".to_string(),
            software_encoders: sw_encoders,
            ..Default::default()
        };
    }

    let resolved_device = {
        let trimmed = requested_device.trim();
        if !trimmed.is_empty() {
            trimmed.to_string()
        } else if backend_norm == "vaapi" || backend_norm == "qsv" {
            "/dev/dri/renderD128".to_string()
        } else if backend_norm == "cuda" || backend_norm == "nvenc" {
            "0".to_string()
        } else {
            String::new()
        }
    };

    let libav_ver = libav_version_string();
    let cache_dir = std::env::var("GOBY_GPU_CACHE_DIR")
        .ok()
        .map(|s| s.trim().to_string())
        .filter(|s| !s.is_empty());

    let non_vk_fingerprint = if backend_norm != "vulkan" {
        let (vendor_id, device_id) = read_drm_pci_ids(&resolved_device);
        let driver_ver = read_driver_version_hint(&vendor_id, &backend_norm);
        let fp = hw_probe_fingerprint(
            &backend_norm,
            &resolved_device,
            &vendor_id,
            &device_id,
            &driver_ver,
            &libav_ver,
        );
        if let Some(ref dir) = cache_dir {
            if let Some(cached) = load_cached_hw_probe(Path::new(dir), &fp) {
                return cached;
            }
        }
        Some(fp)
    } else {
        None
    };

    let mut hw = PersistentHwState::new();
    let hello = HelloPayload {
        hw_backend: backend_norm.clone(),
        hw_device: resolved_device.clone(),
        cache_dir: String::new(),
        lane: "interactive".to_string(),
        max_concurrent_jobs: 1,
        ..Default::default()
    };
    hw.init(&hello);
    if !hw.hw_context_warm || hw.hw_device_ctx.is_none() {
        return HardwareProbeOutput {
            backend: "software".to_string(),
            software_encoders: sw_encoders,
            ..Default::default()
        };
    }

    if backend_norm == "vulkan" {
        let Some(ref vk_dev) = hw.vulkan_ctx else {
            return HardwareProbeOutput {
                backend: "software".to_string(),
                software_encoders: sw_encoders,
                ..Default::default()
            };
        };
        let Ok(vk_info) = (unsafe { goby_placebo::query_av_vulkan_device_info(vk_dev.as_ptr()) })
        else {
            return HardwareProbeOutput {
                backend: "software".to_string(),
                software_encoders: sw_encoders,
                ..Default::default()
            };
        };
        let allow_sw = goby_placebo::PipelineMode::allow_sw_vulkan_from_env();
        let vk_fp = vulkan_probe_fingerprint(&hw.hw_device, &vk_info, &libav_ver, allow_sw);
        if let Some(ref dir) = cache_dir {
            if let Some(cached) = load_cached_hw_probe(Path::new(dir), &vk_fp) {
                return cached;
            }
        }
        let placebo_vk_render_ok = if vk_info.is_software_cpu() && !allow_sw {
            false
        } else {
            micro_probe_vulkan_placebo_render(&hw)
        };
        let output = build_vulkan_probe_output(
            &vk_info,
            &hw.hw_device,
            allow_sw,
            hw.pl_vulkan_shared,
            placebo_vk_render_ok,
            sw_encoders,
            |codec| {
                let cid = match codec {
                    "h264" => ffi::AV_CODEC_ID_H264,
                    "hevc" => ffi::AV_CODEC_ID_HEVC,
                    "av1" => ffi::AV_CODEC_ID_AV1,
                    _ => return false,
                };
                codec_supports_hw_decode(cid, hw.hw_device_type)
            },
            |codec, sw_fmt| {
                hw_encoder_name("vulkan", codec)
                    .map(|enc| micro_probe_hw_encoder(&hw, enc, sw_fmt))
                    .unwrap_or(false)
            },
        );
        if output.backend == "vulkan" {
            if let Some(ref dir) = cache_dir {
                save_cached_hw_probe(Path::new(dir), &vk_fp, &output);
            }
        }
        return output;
    }

    let mut encode_caps = Vec::new();
    for codec in ["h264", "hevc", "av1"] {
        if let Some(enc_name) = hw_encoder_name(&backend_norm, codec) {
            let ok8 = micro_probe_hw_encoder(&hw, enc_name, ffi::AV_PIX_FMT_NV12);
            let ok10 = codec != "h264"
                && micro_probe_hw_encoder(&hw, enc_name, ffi::AV_PIX_FMT_P010LE);
            if ok8 || ok10 {
                encode_caps.push(ProbeCodecCap {
                    codec: codec.to_string(),
                    profiles: Vec::new(),
                    max_bit_depth: if ok10 { 10 } else { 8 },
                    chroma: vec!["420".to_string()],
                });
            }
        }
    }

    let mut decode_caps = Vec::new();
    let dec_candidates: &[(&str, ffi::AVCodecID, i32)] = &[
        ("h264", ffi::AV_CODEC_ID_H264, 8),
        ("hevc", ffi::AV_CODEC_ID_HEVC, 10),
        ("av1", ffi::AV_CODEC_ID_AV1, 10),
        ("vp9", ffi::AV_CODEC_ID_VP9, 10),
        ("mpeg2video", ffi::AV_CODEC_ID_MPEG2VIDEO, 8),
    ];
    for &(name, cid, max_depth) in dec_candidates {
        if codec_supports_hw_decode(cid, hw.hw_device_type) {
            decode_caps.push(ProbeCodecCap {
                codec: name.to_string(),
                profiles: Vec::new(),
                max_bit_depth: max_depth,
                chroma: vec!["420".to_string()],
            });
        }
    }

    let has_direct_placebo = hw.pl_ctx.is_some();
    let is_cuda_backend = backend_norm == "nvenc" || backend_norm == "cuda";
    let filters = ProbeFilterCap {
        scale_vaapi: backend_norm == "vaapi"
            && has_direct_placebo
            && goby_placebo::ffi::has_vaapi(),
        vulkan_libplacebo: has_direct_placebo,
        vulkan_yadif: has_direct_placebo,
        scale_cuda: is_cuda_backend && has_direct_placebo,
    };

    if encode_caps.is_empty() && decode_caps.is_empty() && !filters.vulkan_libplacebo {
        return HardwareProbeOutput {
            backend: "software".to_string(),
            software_encoders: sw_encoders,
            ..Default::default()
        };
    }

    let vendor = detect_gpu_vendor_sysfs(&backend_norm, &hw.hw_device);
    let output = HardwareProbeOutput {
        backend: backend_norm,
        device_path: hw.hw_device.clone(),
        vendor,
        decode: decode_caps,
        encode: encode_caps,
        filters,
        software_encoders: sw_encoders,
    };

    if let (Some(ref dir), Some(ref fp)) = (cache_dir, non_vk_fingerprint) {
        save_cached_hw_probe(Path::new(dir), fp, &output);
    }
    output
}

/// Pre-warms hardware encoder context and compiles Vulkan `libplacebo` SPIR-V
/// shaders via a real 1-frame 64x64 micro-probe at startup.
pub fn warmup_gpu_caches(requested_backend: &str, requested_device: &str, cache_dir: &str) -> i32 {
    let backend_norm = requested_backend.trim().to_ascii_lowercase();
    let allow_sw_placebo = goby_placebo::PipelineMode::from_env() == goby_placebo::PipelineMode::Placebo
        && goby_placebo::PipelineMode::allow_sw_vulkan_from_env();
    if (backend_norm.is_empty() || backend_norm == "software" || backend_norm == "cpu")
        && !allow_sw_placebo
    {
        return 0;
    }
    let mut hw = PersistentHwState::new();
    let hello = HelloPayload {
        hw_backend: if backend_norm.is_empty() {
            "software".to_string()
        } else {
            backend_norm.clone()
        },
        hw_device: requested_device.trim().to_string(),
        cache_dir: cache_dir.trim().to_string(),
        lane: "interactive".to_string(),
        max_concurrent_jobs: 1,
        ..Default::default()
    };
    hw.init(&hello);
    let mut warmed = 0;
    if let Some(ref pl_ctx) = hw.pl_ctx {
        match goby_placebo::warmup_passes(pl_ctx) {
            Ok(n) => warmed += n,
            Err(err) => {
                eprintln!(
                    "goby-video-worker: direct libplacebo warmup passes failed: {}",
                    err
                );
            }
        }
    }
    if !hw.hw_context_warm {
        return warmed;
    }
    if let Some(enc_name) = hw_encoder_name(&backend_norm, "h264") {
        if micro_probe_hw_encoder(&hw, enc_name, ffi::AV_PIX_FMT_NV12) {
            warmed += 1;
        }
    }
    warmed
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn amd_vaapi_quirk_guard_flags_known_gfx1150_and_allows_intel_and_other_amd() {
        assert!(is_known_bad_amd_vaapi_quirk("0x1002", "0x150e"));
        assert!(is_known_bad_amd_vaapi_quirk("0x1002", "0x1586"));
        assert!(is_known_bad_amd_vaapi_quirk("0X1002", "0X150E"));
        assert!(!is_known_bad_amd_vaapi_quirk("0x1002", "0x744c"));
        assert!(!is_known_bad_amd_vaapi_quirk("0x8086", "0x56a0"));
        assert!(!is_known_bad_amd_vaapi_quirk("0x8086", "0x150e"));
        assert!(!is_known_bad_amd_vaapi_quirk("", ""));
    }

    #[test]
    fn hw_probe_fingerprint_and_disk_cache_round_trip() {
        let fp1 = hw_probe_fingerprint(
            "vaapi",
            "/dev/dri/renderD128",
            "0x8086",
            "0x56a0",
            "6.12.0",
            "ffmpeg-7.1",
        );
        let fp2 = hw_probe_fingerprint(
            "vaapi",
            "/dev/dri/renderD128",
            "0x8086",
            "0x56a0",
            "6.12.0",
            "ffmpeg-7.1",
        );
        let fp_new_drv = hw_probe_fingerprint(
            "vaapi",
            "/dev/dri/renderD128",
            "0x8086",
            "0x56a0",
            "6.13.0",
            "ffmpeg-7.1",
        );
        assert_eq!(fp1, fp2);
        assert_ne!(fp1, fp_new_drv);
        assert!(fp1.starts_with("vaapi-"));

        let tmp_dir = std::env::temp_dir().join(format!(
            "goby-hwprobe-cache-test-{}",
            std::process::id()
        ));
        let _ = std::fs::remove_dir_all(&tmp_dir);

        let sample = HardwareProbeOutput {
            backend: "vaapi".to_string(),
            device_path: "/dev/dri/renderD128".to_string(),
            vendor: "intel".to_string(),
            decode: vec![ProbeCodecCap {
                codec: "hevc".to_string(),
                profiles: Vec::new(),
                max_bit_depth: 10,
                chroma: vec!["420".to_string()],
            }],
            encode: vec![ProbeCodecCap {
                codec: "h264".to_string(),
                profiles: Vec::new(),
                max_bit_depth: 8,
                chroma: vec!["420".to_string()],
            }],
            filters: ProbeFilterCap {
                scale_vaapi: true,
                vulkan_libplacebo: true,
                vulkan_yadif: false,
                scale_cuda: false,
            },
            software_encoders: vec!["h264".to_string()],
        };

        assert!(load_cached_hw_probe(&tmp_dir, &fp1).is_none());
        save_cached_hw_probe(&tmp_dir, &fp1, &sample);
        let loaded = load_cached_hw_probe(&tmp_dir, &fp1).expect("cached probe hit");
        assert_eq!(loaded, sample);
        assert!(load_cached_hw_probe(&tmp_dir, &fp_new_drv).is_none());

        let _ = std::fs::remove_dir_all(&tmp_dir);
    }

    #[test]
    fn probe_filter_cap_round_trips_live_fields() {
        let cap = ProbeFilterCap {
            scale_vaapi: true,
            vulkan_libplacebo: true,
            vulkan_yadif: true,
            scale_cuda: false,
        };
        let raw =
            String::from_utf8(goby_helper_wire::wire::to_json_vec(&cap).unwrap()).unwrap();
        assert!(raw.contains("\"scale_vaapi\":true"));
        assert!(raw.contains("\"vulkan_libplacebo\":true"));
        assert!(!raw.contains("deinterlace_vaapi"));
        assert!(!raw.contains("tonemap_cuda"));
        assert!(!raw.contains("scale_qsv"));
        let roundtrip: ProbeFilterCap =
            goby_helper_wire::wire::from_json_slice(raw.as_bytes()).unwrap();
        assert_eq!(roundtrip, cap);
    }

    #[test]
    fn vulkan_probe_gates_sw_icd_video_queues_shared_device_and_fingerprint() {
        let amd_info = goby_placebo::VulkanDeviceInfo {
            vendor_id: 0x1002,
            device_id: 0x744c,
            driver_version: 0x0600_0001,
            device_type: goby_placebo::ffi::GOBY_VK_DEVICE_TYPE_DISCRETE_GPU,
            encode_codecs: goby_placebo::ffi::GOBY_VK_CODEC_H264
                | goby_placebo::ffi::GOBY_VK_CODEC_HEVC,
            decode_codecs: goby_placebo::ffi::GOBY_VK_CODEC_H264
                | goby_placebo::ffi::GOBY_VK_CODEC_HEVC
                | goby_placebo::ffi::GOBY_VK_CODEC_AV1,
            device_name: "AMD Radeon RX 7900".to_string(),
        };

        // 1. Fingerprint distinguishes device/driver even when device_path is "" or "0".
        let fp_a = vulkan_probe_fingerprint("0", &amd_info, "ffmpeg-7.1", false);
        let mut amd_newer_drv = amd_info.clone();
        amd_newer_drv.driver_version = 0x0600_0002;
        let fp_b = vulkan_probe_fingerprint("0", &amd_newer_drv, "ffmpeg-7.1", false);
        assert_ne!(fp_a, fp_b);
        assert!(fp_a.starts_with("vulkan-"));

        // 2. Real Vulkan Video GPU with shared VkDevice & passing render probe.
        let out_ok = build_vulkan_probe_output(
            &amd_info,
            "0",
            false,
            true,
            true,
            vec!["h264".to_string()],
            |_| true,
            |codec, fmt| {
                codec == "h264" && fmt == ffi::AV_PIX_FMT_NV12
                    || codec == "hevc"
                        && (fmt == ffi::AV_PIX_FMT_NV12 || fmt == ffi::AV_PIX_FMT_P010LE)
            },
        );
        assert_eq!(out_ok.backend, "vulkan");
        assert_eq!(out_ok.vendor, "amd");
        assert!(out_ok.filters.vulkan_libplacebo);
        assert!(out_ok.filters.vulkan_yadif);
        assert_eq!(out_ok.decode.len(), 3);
        assert_eq!(out_ok.encode.len(), 2);
        assert_eq!(out_ok.encode[0].codec, "h264");
        assert_eq!(out_ok.encode[0].max_bit_depth, 8);
        assert_eq!(out_ok.encode[1].codec, "hevc");
        assert_eq!(out_ok.encode[1].max_bit_depth, 10);

        // 3. Unshared VkDevice (pl_vulkan_shared=false) must disable Vulkan encode and filters.
        let out_unshared = build_vulkan_probe_output(
            &amd_info,
            "0",
            false,
            false,
            true,
            vec!["h264".to_string()],
            |_| true,
            |_, _| true,
        );
        assert_eq!(out_unshared.backend, "vulkan");
        assert!(out_unshared.encode.is_empty());
        assert!(!out_unshared.filters.vulkan_libplacebo);
        assert!(!out_unshared.filters.vulkan_yadif);

        // 4. Software CPU Vulkan ICD (Lavapipe) rejected when allow_sw=false, and falls
        //    back to software when no Vulkan Video queues exist even with allow_sw=true.
        let lavapipe_info = goby_placebo::VulkanDeviceInfo {
            vendor_id: 0x10005,
            device_id: 0,
            driver_version: 1,
            device_type: goby_placebo::ffi::GOBY_VK_DEVICE_TYPE_CPU,
            encode_codecs: 0,
            decode_codecs: 0,
            device_name: "llvmpipe".to_string(),
        };
        let out_sw_blocked = build_vulkan_probe_output(
            &lavapipe_info,
            "",
            false,
            true,
            true,
            vec!["h264".to_string()],
            |_| true,
            |_, _| true,
        );
        assert_eq!(out_sw_blocked.backend, "software");
        assert!(out_sw_blocked.encode.is_empty());
        assert!(out_sw_blocked.decode.is_empty());

        let out_sw_no_queues = build_vulkan_probe_output(
            &lavapipe_info,
            "",
            true,
            true,
            true,
            vec!["h264".to_string()],
            |_| true,
            |_, _| true,
        );
        assert_eq!(out_sw_no_queues.backend, "software");
        assert!(out_sw_no_queues.encode.is_empty());
        assert!(out_sw_no_queues.decode.is_empty());
    }
}
