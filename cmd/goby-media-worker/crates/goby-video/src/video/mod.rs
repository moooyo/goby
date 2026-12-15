mod bitmap_sub;
mod color;
mod cpu_pipe;
mod encoder;
mod pipeline;

pub use encoder::can_use_direct_placebo_pipeline;
pub(crate) use encoder::verify_placebo_codec_ctx_agreement;
pub use pipeline::run_window_cmaf;

#[cfg(test)]
mod tests {
    use std::ptr;

    use super::color::should_preserve_hdr;
    use super::encoder::{resolve_video_encoder_name, VideoEncPipe};
    use super::pipeline::{resolve_chunk_duration_ms, resolve_first_chunk_duration_ms};
    use goby_helper_wire::JobStartPayload;
    use goby_libav::{ffi, rational, to_cstring, AvCodecCtx};
    use crate::hw::PersistentHwState;

    #[test]
    fn chunk_duration_resolution_matches_grid_rules() {
        assert_eq!(resolve_chunk_duration_ms(4000, 0), 500);
        assert_eq!(resolve_chunk_duration_ms(2000, 0), 500);
        assert_eq!(resolve_chunk_duration_ms(1000, 0), 0);
        assert_eq!(resolve_chunk_duration_ms(4000, -1), 0);
        assert_eq!(resolve_chunk_duration_ms(4000, 500), 500);
        assert_eq!(resolve_chunk_duration_ms(4000, 4000), 0);
        assert_eq!(resolve_chunk_duration_ms(0, 0), 500);
    }

    #[test]
    fn first_chunk_duration_resolution_halves_initial_chunk() {
        assert_eq!(resolve_first_chunk_duration_ms(500), 250);
        assert_eq!(resolve_first_chunk_duration_ms(400), 200);
        assert_eq!(resolve_first_chunk_duration_ms(1000), 250);
        assert_eq!(resolve_first_chunk_duration_ms(250), 250);
        assert_eq!(resolve_first_chunk_duration_ms(0), 0);
    }

    #[test]
    fn encoder_name_resolution_covers_all_backends() {
        assert_eq!(resolve_video_encoder_name("h264", ""), Some("libx264"));
        assert_eq!(
            resolve_video_encoder_name("hevc", "software"),
            Some("libx265")
        );
        assert_eq!(
            resolve_video_encoder_name("h264", "vaapi"),
            Some("h264_vaapi")
        );
        assert_eq!(
            resolve_video_encoder_name("hevc", "nvenc"),
            Some("hevc_nvenc")
        );
        assert_eq!(resolve_video_encoder_name("av1", "qsv"), Some("av1_qsv"));
        assert_eq!(
            resolve_video_encoder_name("h264", "videotoolbox"),
            Some("h264_videotoolbox")
        );
        assert_eq!(
            resolve_video_encoder_name("hevc", "videotoolbox"),
            Some("hevc_videotoolbox")
        );
        assert_eq!(resolve_video_encoder_name("av1", "videotoolbox"), None);
        assert_eq!(
            resolve_video_encoder_name("h264", "vulkan"),
            Some("h264_vulkan")
        );
        assert_eq!(
            resolve_video_encoder_name("hevc", "vulkan"),
            Some("hevc_vulkan")
        );
        assert_eq!(
            resolve_video_encoder_name("av1", "vulkan"),
            Some("av1_vulkan")
        );
        assert_eq!(resolve_video_encoder_name("vp9", "vaapi"), None);
    }

    #[test]
    fn preserve_hdr_rules_reject_h264_and_dolby_vision() {
        let mut job = JobStartPayload {
            preserve_hdr: true,
            source_hdr: "hdr10".to_string(),
            video_codec: "hevc".to_string(),
            ..Default::default()
        };
        assert!(should_preserve_hdr(&job));

        job.video_codec = "h264".to_string();
        assert!(!should_preserve_hdr(&job));

        job.video_codec = "hevc".to_string();
        job.source_hdr = "dolbyvision".to_string();
        assert!(!should_preserve_hdr(&job));

        job.dv_profile = 5;
        job.dv_bl_compat_id = 0;
        assert!(!should_preserve_hdr(&job));

        job.dv_profile = 8;
        job.dv_bl_compat_id = 1;
        assert!(should_preserve_hdr(&job));

        job.dv_profile = 7;
        job.dv_bl_compat_id = 6;
        assert!(should_preserve_hdr(&job));
    }

    #[test]
    fn video_enc_pipe_try_reset_drained_encoder_respects_encoder_flush_cap() {
        let hw = PersistentHwState::software_only();
        let mut vp = VideoEncPipe::new(&hw);
        vp.enc_drained = true;
        assert!(!vp.try_reset_drained_encoder());
        assert!(vp.enc_drained);

        let codec = ["mpeg4", "libx264"].iter().find_map(|name| {
            let c = to_cstring(name)?;
            let p = unsafe { ffi::avcodec_find_encoder_by_name(c.as_ptr()) };
            if p.is_null() { None } else { Some((*name, p)) }
        });
        let Some((name, enc)) = codec else {
            return;
        };
        let mut enc_ctx = AvCodecCtx::alloc(enc).expect("alloc video enc ctx");
        let open_rc = unsafe {
            let ep = enc_ctx.as_mut_ptr();
            (*ep).width = 64;
            (*ep).height = 64;
            (*ep).pix_fmt = ffi::AV_PIX_FMT_YUV420P;
            (*ep).time_base = rational(1, 25);
            (*ep).framerate = rational(25, 1);
            ffi::avcodec_open2(ep, enc, ptr::null_mut())
        };
        assert!(open_rc >= 0, "open test video encoder failed: {}", open_rc);

        let supports_flush =
            name != "libx264" && unsafe { goby_libav::codec_supports_encoder_flush(enc_ctx.as_ptr()) };
        vp.enc_ctx = Some(enc_ctx);
        vp.enc_name = name;
        vp.enc_drained = true;
        let reset_ok = vp.try_reset_drained_encoder();
        assert_eq!(reset_ok, supports_flush);
        assert_eq!(vp.enc_drained, !supports_flush);
    }

    #[test]
    fn real_libavcodec_video_encoders_roundtrip_through_pure_rust_cmaf_arena() {
        use std::ffi::c_int;
        use std::fs::File;
        use std::io::{Read, Seek, SeekFrom};
        use std::sync::Arc;

        use goby_helper_wire::CancelState;
        use goby_libav::{av_err_eagain, av_err_eof, av_nopts, AvDict, AvFormatInput, AvFrame, AvPacket};
        use goby_mediaframe::{
            CmafWriter, Codec, MediaFrameConfig, SampleInput, TrackConfig, VideoColorInfo,
            FLAG_ARENA_OFFSET, FLAG_VIDEO, HEADER_SIZE, NOPTS, TYPE_INIT, TYPE_PART,
        };

        let cases: &[(&str, Codec, ffi::AVCodecID)] = &[
            ("libx264", Codec::H264, ffi::AV_CODEC_ID_H264),
            ("libx265", Codec::Hevc, ffi::AV_CODEC_ID_HEVC),
            ("libsvtav1", Codec::Av1, ffi::AV_CODEC_ID_AV1),
        ];

        let mut tested = 0usize;
        for &(enc_name, cmaf_codec, expected_id) in cases {
            let cname = to_cstring(enc_name).unwrap();
            let enc = unsafe { ffi::avcodec_find_encoder_by_name(cname.as_ptr()) };
            if enc.is_null() {
                continue;
            }
            tested += 1;

            let mut enc_ctx = AvCodecCtx::alloc(enc).expect("alloc enc ctx");
            let mut opts = AvDict::new();
            match enc_name {
                "libx264" => {
                    opts.set("preset", "ultrafast");
                    opts.set("bf", "0");
                }
                "libx265" => {
                    opts.set("preset", "ultrafast");
                    opts.set("x265-params", "repeat-headers=1:bframes=0:log-level=error");
                }
                "libsvtav1" => {
                    opts.set("preset", "12");
                }
                _ => {}
            }
            let open_rc = unsafe {
                let ep = enc_ctx.as_mut_ptr();
                (*ep).width = 128;
                (*ep).height = 96;
                (*ep).pix_fmt = ffi::AV_PIX_FMT_YUV420P;
                (*ep).time_base = rational(1, 90_000);
                (*ep).framerate = rational(24, 1);
                (*ep).gop_size = 24;
                (*ep).max_b_frames = 0;
                (*ep).flags |= ffi::AV_CODEC_FLAG_GLOBAL_HEADER as c_int;
                (*ep).color_primaries = ffi::AVCOL_PRI_BT709;
                (*ep).color_trc = ffi::AVCOL_TRC_BT709;
                (*ep).colorspace = ffi::AVCOL_SPC_BT709;
                (*ep).color_range = ffi::AVCOL_RANGE_MPEG;
                ffi::avcodec_open2(ep, enc, opts.as_mut_ptr_ptr())
            };
            drop(opts);
            assert!(open_rc >= 0, "open {} failed: {}", enc_name, open_rc);

            let extradata = unsafe {
                let ep = enc_ctx.as_ptr();
                if !(*ep).extradata.is_null() && (*ep).extradata_size > 0 {
                    std::slice::from_raw_parts((*ep).extradata, (*ep).extradata_size as usize)
                        .to_vec()
                } else {
                    Vec::new()
                }
            };

            let mut tc = TrackConfig::video(cmaf_codec, 128, 96, 90_000);
            tc.default_sample_duration = 3_750;
            tc.pixel_aspect = Some((1, 1));
            tc.color_info = Some(VideoColorInfo {
                primaries: 1,
                transfer: 1,
                matrix: 1,
                full_range: false,
            });
            tc.codec_config = extradata;

            // Exercise zero-copy Arena FD path end-to-end.
            let arena_path = std::env::temp_dir().join(format!(
                "goby-video-cmaf-arena-{}-{}.bin",
                enc_name,
                std::process::id()
            ));
            let arena_w = std::fs::OpenOptions::new()
                .read(true)
                .write(true)
                .create(true)
                .truncate(true)
                .open(&arena_path)
                .unwrap();
            let mut arena_r = arena_w.try_clone().unwrap();
            let _ = std::fs::remove_file(&arena_path);

            let mut writer = CmafWriter::with_arena(
                MediaFrameConfig {
                    stream_epoch: 1,
                    grid_duration_ms: 4000,
                    anchor_start_ms: 0,
                    start_sequence: 0,
                    start_segment: 0,
                    schedule: Vec::new(),
                    track_flags: FLAG_VIDEO,
                },
                Some(arena_w),
            );
            let vt = writer.add_track(tc).expect("add_track");
            let mut wire = Vec::new();
            writer.emit_init(&mut wire).expect("emit_init");

            let mut frame = AvFrame::alloc().unwrap();
            let mut pkt = AvPacket::alloc().unwrap();
            let nopts = av_nopts();
            let eagain = av_err_eagain();
            let eof = av_err_eof();
            for i in 0..12i64 {
                unsafe {
                    let fp = frame.as_mut_ptr();
                    ffi::av_frame_unref(fp);
                    (*fp).width = 128;
                    (*fp).height = 96;
                    (*fp).format = ffi::AV_PIX_FMT_YUV420P as c_int;
                    assert!(ffi::av_frame_get_buffer(fp, 0) >= 0);
                    for r in 0..96 {
                        let row = std::slice::from_raw_parts_mut(
                            (*fp).data[0].add((r * (*fp).linesize[0]) as usize),
                            128,
                        );
                        row.fill(((i * 17 + r as i64) & 0xFF) as u8);
                    }
                    for p in 1..=2 {
                        for r in 0..48 {
                            let row = std::slice::from_raw_parts_mut(
                                (*fp).data[p].add((r * (*fp).linesize[p]) as usize),
                                64,
                            );
                            row.fill(128);
                        }
                    }
                    (*fp).pts = i * 3_750;
                    if i == 0 || i == 6 {
                        (*fp).pict_type = ffi::AV_PICTURE_TYPE_I;
                        ffi::goby_frame_set_key(fp, 1);
                    }
                    assert!(ffi::avcodec_send_frame(enc_ctx.as_mut_ptr(), fp) >= 0);
                }
                loop {
                    let rc = unsafe {
                        ffi::avcodec_receive_packet(enc_ctx.as_mut_ptr(), pkt.as_mut_ptr())
                    };
                    if rc == eagain || rc == eof {
                        break;
                    }
                    assert!(rc >= 0);
                    unsafe {
                        let p = pkt.as_ptr();
                        let is_kf = ((*p).flags & (ffi::AV_PKT_FLAG_KEY as c_int)) != 0;
                        if is_kf && writer.has_buffered_samples() {
                            writer
                                .flush_fragment(
                                    &mut wire,
                                    if (*p).dts != nopts {
                                        Some((*p).dts)
                                    } else {
                                        None
                                    },
                                )
                                .unwrap();
                        }
                        let data = std::slice::from_raw_parts((*p).data, (*p).size as usize);
                        writer
                            .push_sample(
                                vt,
                                SampleInput {
                                    dts: if (*p).dts != nopts { (*p).dts } else { NOPTS },
                                    pts: if (*p).pts != nopts { (*p).pts } else { NOPTS },
                                    duration: (*p).duration.max(0) as u32,
                                    is_keyframe: is_kf,
                                    data,
                                },
                            )
                            .unwrap();
                    }
                    pkt.unref();
                }
            }
            unsafe {
                let _ = ffi::avcodec_send_frame(enc_ctx.as_mut_ptr(), ptr::null());
            }
            loop {
                let rc =
                    unsafe { ffi::avcodec_receive_packet(enc_ctx.as_mut_ptr(), pkt.as_mut_ptr()) };
                if rc == eagain || rc == eof || rc < 0 {
                    break;
                }
                unsafe {
                    let p = pkt.as_ptr();
                    let is_kf = ((*p).flags & (ffi::AV_PKT_FLAG_KEY as c_int)) != 0;
                    let data = std::slice::from_raw_parts((*p).data, (*p).size as usize);
                    writer
                        .push_sample(
                            vt,
                            SampleInput {
                                dts: if (*p).dts != nopts { (*p).dts } else { NOPTS },
                                pts: if (*p).pts != nopts { (*p).pts } else { NOPTS },
                                duration: (*p).duration.max(0) as u32,
                                is_keyframe: is_kf,
                                data,
                            },
                        )
                        .unwrap();
                }
                pkt.unref();
            }
            writer.finish(&mut wire).expect("finish");

            // Reassemble raw fMP4 from 40-byte Arena descriptors and demux via libavformat!
            let mut fmp4 = Vec::new();
            let mut off = 0usize;
            while off < wire.len() {
                let hdr = &wire[off..off + HEADER_SIZE];
                let ftype = hdr[2] & 0x0F;
                let flags = hdr[3];
                let plen = u32::from_be_bytes([hdr[28], hdr[29], hdr[30], hdr[31]]) as usize;
                off += HEADER_SIZE;
                if ftype == TYPE_INIT || ftype == TYPE_PART {
                    assert_ne!(flags & FLAG_ARENA_OFFSET, 0);
                    let arena_off = u64::from_be_bytes(wire[off..off + 8].try_into().unwrap());
                    off += 8;
                    arena_r.seek(SeekFrom::Start(arena_off)).unwrap();
                    let start = fmp4.len();
                    fmp4.resize(start + plen, 0);
                    arena_r.read_exact(&mut fmp4[start..]).unwrap();
                }
            }
            assert!(!fmp4.is_empty());

            let mp4_path = std::env::temp_dir().join(format!(
                "goby-video-cmaf-rt-{}-{}.mp4",
                enc_name,
                std::process::id()
            ));
            std::fs::write(&mp4_path, &fmp4).expect("write fmp4");
            let in_file = File::open(&mp4_path).expect("open fmp4");
            let _ = std::fs::remove_file(&mp4_path);

            let cancel = Arc::new(CancelState::new());
            let probe_job = JobStartPayload {
                input_mode: "fd".to_string(),
                ..Default::default()
            };
            let mut ifmt = AvFormatInput::open(&probe_job, Some(in_file), &cancel)
                .unwrap_or_else(|e| panic!("libavformat failed to demux {} CMAF: {:?}", enc_name, e));
            unsafe {
                let fmt = ifmt.as_mut_ptr();
                assert_eq!((*fmt).nb_streams, 1);
                let par = (*(*(*fmt).streams)).codecpar;
                assert_eq!((*par).codec_id, expected_id);
                assert_eq!((*par).width, 128);
                assert_eq!((*par).height, 96);
                assert_eq!((*par).color_primaries, ffi::AVCOL_PRI_BT709);
                assert_eq!((*par).color_trc, ffi::AVCOL_TRC_BT709);
                assert_eq!((*par).color_space, ffi::AVCOL_SPC_BT709);
            }

            // Decode every demuxed packet with libavcodec to prove 100% playable bitstream!
            let dec = unsafe { ffi::avcodec_find_decoder(expected_id) };
            assert!(!dec.is_null(), "decoder missing for {}", enc_name);
            let mut dec_ctx = AvCodecCtx::alloc(dec).unwrap();
            unsafe {
                let par = (*(*(*ifmt.as_mut_ptr()).streams)).codecpar;
                assert!(ffi::avcodec_parameters_to_context(dec_ctx.as_mut_ptr(), par) >= 0);
                assert!(ffi::avcodec_open2(dec_ctx.as_mut_ptr(), dec, ptr::null_mut()) >= 0);
            }
            let mut decoded_frames = 0usize;
            while unsafe { ffi::av_read_frame(ifmt.as_mut_ptr(), pkt.as_mut_ptr()) } >= 0 {
                unsafe {
                    assert!(
                        ffi::avcodec_send_packet(dec_ctx.as_mut_ptr(), pkt.as_ptr()) >= 0,
                        "{}: decoder rejected pure-Rust CMAF packet",
                        enc_name
                    );
                    while ffi::avcodec_receive_frame(dec_ctx.as_mut_ptr(), frame.as_mut_ptr()) >= 0
                    {
                        assert_eq!((*frame.as_ptr()).width, 128);
                        assert_eq!((*frame.as_ptr()).height, 96);
                        decoded_frames += 1;
                        frame.unref();
                    }
                }
                pkt.unref();
            }
            unsafe {
                let _ = ffi::avcodec_send_packet(dec_ctx.as_mut_ptr(), ptr::null());
                while ffi::avcodec_receive_frame(dec_ctx.as_mut_ptr(), frame.as_mut_ptr()) >= 0 {
                    decoded_frames += 1;
                    frame.unref();
                }
            }
            assert_eq!(
                decoded_frames, 12,
                "{}: expected all 12 frames decoded cleanly from pure-Rust CMAF",
                enc_name
            );
        }
        assert!(tested > 0, "expected at least one video encoder (libx264/libx265/libsvtav1)");
    }
}
