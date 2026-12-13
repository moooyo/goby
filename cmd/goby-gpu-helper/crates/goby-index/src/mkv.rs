use std::collections::HashMap;

use super::types::{
    build_dfla_payload, normalize_iso639_lang, opus_head_to_dops, parse_flac_metadata, rescale_i64,
    synthesize_aac_asc, synthesize_dac3_from_frame, synthesize_dec3_from_frame, Codec, ColorInfo,
    ContainerTables, IndexError, Keyframe, MkvCueEntry, MkvMultiAudioIndex, MkvTrackInfo,
    MultiAudioIndex, MultiAudioTrack, SubtitleTrack, TrackConfig, MAX_INDEX_MEMORY_BYTES,
    MAX_MKV_BLOCK_BYTES, MAX_MKV_CLUSTER_BYTES, MAX_MKV_CUES_BYTES, MAX_MKV_HEADER_ELEMENT_BYTES,
    MAX_MKV_REORDER_DEPTH, MKV_TRAILING_CUES_SCAN_BYTES,
};
use super::IndexReader;

const MKV_ID_HEADER: u32 = 0x1A45_DFA3;
const MKV_ID_DOC_TYPE: u32 = 0x4282;
const MKV_ID_SEGMENT: u32 = 0x1853_8067;
const MKV_ID_SEEK_HEAD: u32 = 0x114D_9B74;
const MKV_ID_SEEK: u32 = 0x4DBB;
const MKV_ID_SEEK_ID: u32 = 0x53AB;
const MKV_ID_SEEK_POSITION: u32 = 0x53AC;
const MKV_ID_INFO: u32 = 0x1549_A966;
const MKV_ID_TIMESTAMP_SCALE: u32 = 0x2AD7_B1;
const MKV_ID_DURATION: u32 = 0x4489;
const MKV_ID_TRACKS: u32 = 0x1654_AE6B;
const MKV_ID_TRACK_ENTRY: u32 = 0xAE;
const MKV_ID_TRACK_NUMBER: u32 = 0xD7;
const MKV_ID_TRACK_TYPE: u32 = 0x83;
const MKV_ID_FLAG_DEFAULT: u32 = 0x88;
const MKV_ID_FLAG_FORCED: u32 = 0x55AA;
const MKV_ID_DEFAULT_DURATION: u32 = 0x23E3_83;
const MKV_ID_TRACK_NAME: u32 = 0x536E;
const MKV_ID_LANGUAGE: u32 = 0x22B5_9C;
const MKV_ID_LANGUAGE_BCP47: u32 = 0x22B5_9D;
const MKV_ID_CODEC_ID: u32 = 0x86;
const MKV_ID_CODEC_PRIVATE: u32 = 0x63A2;
const MKV_ID_BLOCK_ADD_MAPPING: u32 = 0x41E4;
const MKV_ID_BLOCK_ADD_ID_TYPE: u32 = 0x41E7;
const MKV_ID_BLOCK_ADD_ID_EXTRA_DATA: u32 = 0x41ED;
const MKV_ID_CONTENT_ENCODINGS: u32 = 0x6D80;
const MKV_ID_CONTENT_ENCODING: u32 = 0x6240;
const MKV_ID_CONTENT_ENCODING_TYPE: u32 = 0x5033;
const MKV_ID_CONTENT_COMPRESSION: u32 = 0x5034;
const MKV_ID_CONTENT_ENCRYPTION: u32 = 0x5035;
const MKV_ID_VIDEO: u32 = 0xE0;
const MKV_ID_PIXEL_WIDTH: u32 = 0xB0;
const MKV_ID_PIXEL_HEIGHT: u32 = 0xBA;
const MKV_ID_COLOUR: u32 = 0x55B0;
const MKV_ID_MATRIX_COEFFS: u32 = 0x55B1;
const MKV_ID_COLOR_RANGE: u32 = 0x55B9;
const MKV_ID_TRANSFER_CHARS: u32 = 0x55BA;
const MKV_ID_PRIMARIES: u32 = 0x55BB;
const MKV_ID_MAX_CLL: u32 = 0x55BC;
const MKV_ID_MAX_FALL: u32 = 0x55BD;
const MKV_ID_MASTERING_METADATA: u32 = 0x55D0;
const MKV_ID_PRIMARY_RX: u32 = 0x55D1;
const MKV_ID_PRIMARY_RY: u32 = 0x55D2;
const MKV_ID_PRIMARY_GX: u32 = 0x55D3;
const MKV_ID_PRIMARY_GY: u32 = 0x55D4;
const MKV_ID_PRIMARY_BX: u32 = 0x55D5;
const MKV_ID_PRIMARY_BY: u32 = 0x55D6;
const MKV_ID_WHITE_POINT_X: u32 = 0x55D7;
const MKV_ID_WHITE_POINT_Y: u32 = 0x55D8;
const MKV_ID_LUMINANCE_MAX: u32 = 0x55D9;
const MKV_ID_LUMINANCE_MIN: u32 = 0x55DA;
const MKV_ID_AUDIO: u32 = 0xE1;
const MKV_ID_SAMPLING_FREQ: u32 = 0xB5;
const MKV_ID_OUTPUT_SAMPLING_FREQ: u32 = 0x78B5;
const MKV_ID_CHANNELS: u32 = 0x9F;
const MKV_ID_BIT_DEPTH: u32 = 0x6264;
const MKV_ID_CUES: u32 = 0x1C53_BB6B;
const MKV_ID_CUE_POINT: u32 = 0xBB;
const MKV_ID_CUE_TIME: u32 = 0xB3;
const MKV_ID_CUE_TRACK_POSITIONS: u32 = 0xB7;
const MKV_ID_CUE_TRACK: u32 = 0xF7;
const MKV_ID_CUE_CLUSTER_POSITION: u32 = 0xF1;
const MKV_ID_CLUSTER: u32 = 0x1F43_B675;
const MKV_ID_CLUSTER_TIMESTAMP: u32 = 0xE7;
const MKV_ID_SIMPLE_BLOCK: u32 = 0xA3;
const MKV_ID_BLOCK_GROUP: u32 = 0xA0;
const MKV_ID_BLOCK: u32 = 0xA1;
const MKV_ID_BLOCK_DURATION: u32 = 0x9B;
const MKV_ID_REFERENCE_BLOCK: u32 = 0xFB;
const MKV_ID_CHAPTERS: u32 = 0x1043_A770;
const MKV_ID_ATTACHMENTS: u32 = 0x1941_A469;
const MKV_ID_TAGS: u32 = 0x1254_C367;

struct MkvContainerMeta {
    ebml_header_raw: Vec<u8>,
    seg_data_offset: u64,
    seg_end_offset: u64,
    first_cluster_offset: Option<u64>,
    info_payload: Vec<u8>,
    tracks_payload: Vec<u8>,
    cues_payload: Vec<u8>,
    timestamp_scale: u64,
    duration_ms: i64,
}

struct MkvDecodedBlock<'a> {
    track_number: u64,
    frames: Vec<&'a [u8]>,
}

pub fn index_multi_audio_mkv(
    r: &dyn IndexReader,
    video_track_idx: i32,
    audio_track_idxs: &[i32],
) -> Result<MultiAudioIndex, IndexError> {
    let size = r.size();
    let meta = read_mkv_container_meta(r, size)?;

    let (video_track, mut audio_tracks, resolved_audio_idxs, subtitle_tracks) =
        parse_mkv_tracks_box_multi(
            &meta.tracks_payload,
            meta.timestamp_scale,
            video_track_idx,
            audio_track_idxs,
        )?;

    let cue_track_num = if let Some(ref vt) = video_track {
        vt.track_number
    } else if let Some(first_a) = audio_tracks.first() {
        first_a.track_number
    } else {
        0
    };

    let cues = parse_mkv_cues_box(
        &meta.cues_payload,
        meta.seg_data_offset,
        meta.seg_end_offset,
        meta.timestamp_scale,
        cue_track_num,
    )?;
    if cues.is_empty() {
        return Err(IndexError::unsupported("mkv_no_cues"));
    }

    let raw_header = build_mkv_raw_header(
        &meta.ebml_header_raw,
        &meta.info_payload,
        &meta.tracks_payload,
    );

    let mut mem_used = cues.len().saturating_mul(64) + raw_header.len() + 512;
    if let Some(ref vt) = video_track {
        mem_used += vt.cfg.codec_config.len();
    }
    for a in &audio_tracks {
        mem_used += a.cfg.codec_config.len() + 128;
    }
    for st in &subtitle_tracks {
        mem_used += st.codec_private.len() + 128;
    }
    if mem_used > MAX_INDEX_MEMORY_BYTES {
        return Err(IndexError::unsupported("mkv_index_too_large"));
    }

    let cluster_off = meta
        .first_cluster_offset
        .unwrap_or(cues[0].cluster_offset as u64);
    for a in &mut audio_tracks {
        if a.cmaf_muxable && a.need_frame_config {
            populate_mkv_audio_config_from_cluster(r, meta.seg_end_offset, cluster_off, a)?;
        }
    }

    let (global_max_reorder_depth, video_reorder_shift) = compute_mkv_global_video_reorder(
        r,
        meta.seg_end_offset,
        meta.timestamp_scale,
        video_track.as_ref(),
        &cues,
    );

    let keyframes = if let Some(ref vt) = video_track {
        let v_ts = i64::from(vt.cfg.timescale);
        cues.iter()
            .enumerate()
            .map(|(i, c)| {
                let pts = mkv_time_to_timescale(c.cue_time, meta.timestamp_scale, v_ts);
                Keyframe {
                    sample_index: i as i32,
                    pts,
                    dts: pts,
                    time_ms: c.time_ms,
                    offset: c.cluster_offset,
                }
            })
            .collect()
    } else {
        Vec::new()
    };

    let mut duration_ms = meta.duration_ms;
    if duration_ms <= 0 {
        if let Some(last) = cues.last() {
            duration_ms = last.time_ms;
        }
    }

    let mut origin_ms = 0i64;
    if let Some(first_kf) = keyframes.first() {
        if first_kf.time_ms > 0 {
            origin_ms = first_kf.time_ms;
        }
    } else if let Some(first_cue) = cues.first() {
        if first_cue.time_ms > 0 {
            origin_ms = first_cue.time_ms;
        }
    }

    let audio_out: Vec<MultiAudioTrack> = audio_tracks
        .iter()
        .enumerate()
        .map(|(i, a)| MultiAudioTrack {
            container_track_index: resolved_audio_idxs[i],
            track_number: a.track_number,
            codec_id: a.codec_id.clone(),
            title: a.title.clone(),
            cmaf_muxable: a.cmaf_muxable,
            config: a.cfg.clone(),
        })
        .collect();

    let video_cfg = video_track.as_ref().map(|vt| vt.cfg.clone());

    Ok(MultiAudioIndex {
        container: "mkv",
        duration_ms,
        origin_ms,
        video_track: video_cfg,
        video_track_idx,
        audio_tracks: audio_out,
        subtitle_tracks,
        keyframes,
        global_max_reorder_depth,
        video_reorder_shift,
        tables: ContainerTables::Mkv(MkvMultiAudioIndex {
            file_size: size as i64,
            seg_data_offset: meta.seg_data_offset as i64,
            seg_end_offset: meta.seg_end_offset as i64,
            timestamp_scale: meta.timestamp_scale,
            video: video_track,
            audios: audio_tracks,
            raw_header,
            cues,
        }),
    })
}

fn read_mkv_container_meta(r: &dyn IndexReader, size: u64) -> Result<MkvContainerMeta, IndexError> {
    const INITIAL_WINDOW: usize = 64 << 10;
    let win_len = (size as usize).min(INITIAL_WINDOW);
    let mut win = vec![0u8; win_len];
    r.read_exact_at(&mut win, 0)
        .map_err(|_| IndexError::unsupported("mkv_read_header_failed"))?;

    let (id, el_size, hdr_len, unknown) = read_ebml_header(&win, 0)
        .ok_or_else(|| IndexError::unsupported("mkv_invalid_ebml_header"))?;
    if id != MKV_ID_HEADER || unknown || hdr_len as u64 + el_size > win.len() as u64 {
        return Err(IndexError::unsupported("mkv_invalid_ebml_header"));
    }
    if !validate_mkv_doc_type(&win[hdr_len..hdr_len + el_size as usize]) {
        return Err(IndexError::unsupported("mkv_unsupported_doctype"));
    }
    let pos = hdr_len + el_size as usize;
    let ebml_header_raw = win[..pos].to_vec();

    let (seg_id, seg_size, seg_hdr_len, seg_unknown) = read_ebml_header(&win, pos)
        .ok_or_else(|| IndexError::unsupported("mkv_missing_segment"))?;
    if seg_id != MKV_ID_SEGMENT {
        return Err(IndexError::unsupported("mkv_missing_segment"));
    }
    let seg_data_offset = (pos + seg_hdr_len) as u64;
    let mut seg_end_offset = size;
    if !seg_unknown {
        if let Some(end) = seg_data_offset.checked_add(seg_size) {
            if end < size {
                seg_end_offset = end;
            }
        }
    }

    let mut info_payload: Option<Vec<u8>> = None;
    let mut tracks_payload: Option<Vec<u8>> = None;
    let mut cues_payload: Option<Vec<u8>> = None;
    let mut seek_info_pos: Option<u64> = None;
    let mut seek_tracks_pos: Option<u64> = None;
    let mut seek_cues_pos: Option<u64> = None;
    let mut secondary_seek_heads: Vec<u64> = Vec::new();
    let mut first_cluster_offset: Option<u64> = None;

    let mut cur_offset = seg_data_offset;
    while cur_offset < seg_end_offset {
        let Some((el_id, el_sz, el_hl, el_unk)) =
            read_ebml_header_at(r, seg_end_offset, &win, cur_offset)
        else {
            break;
        };
        if el_id == MKV_ID_CLUSTER {
            first_cluster_offset = Some(cur_offset);
            break;
        }
        let payload_offset = cur_offset + el_hl as u64;
        if el_unk || payload_offset.checked_add(el_sz).is_none_or(|end| end > seg_end_offset) {
            return Err(IndexError::unsupported("mkv_malformed_top_element"));
        }
        match el_id {
            MKV_ID_SEEK_HEAD => {
                if el_sz <= MAX_MKV_HEADER_ELEMENT_BYTES as u64 {
                    if let Some(sh) = read_window_or_reader(
                        r,
                        &win,
                        payload_offset,
                        el_sz as usize,
                        MAX_MKV_HEADER_ELEMENT_BYTES,
                    ) {
                        parse_mkv_seek_head(
                            &sh,
                            &mut seek_info_pos,
                            &mut seek_tracks_pos,
                            &mut seek_cues_pos,
                            Some(&mut secondary_seek_heads),
                        );
                    }
                }
            }
            MKV_ID_INFO => {
                if el_sz > MAX_MKV_HEADER_ELEMENT_BYTES as u64 {
                    return Err(IndexError::unsupported("mkv_info_too_large"));
                }
                let p = read_window_or_reader(
                    r,
                    &win,
                    payload_offset,
                    el_sz as usize,
                    MAX_MKV_HEADER_ELEMENT_BYTES,
                )
                .ok_or_else(|| IndexError::unsupported("mkv_read_info_failed"))?;
                info_payload = Some(p);
            }
            MKV_ID_TRACKS => {
                if el_sz > MAX_MKV_HEADER_ELEMENT_BYTES as u64 {
                    return Err(IndexError::unsupported("mkv_tracks_too_large"));
                }
                let p = read_window_or_reader(
                    r,
                    &win,
                    payload_offset,
                    el_sz as usize,
                    MAX_MKV_HEADER_ELEMENT_BYTES,
                )
                .ok_or_else(|| IndexError::unsupported("mkv_read_tracks_failed"))?;
                tracks_payload = Some(p);
            }
            MKV_ID_CUES => {
                if el_sz > MAX_MKV_CUES_BYTES as u64 {
                    return Err(IndexError::unsupported("mkv_cues_too_large"));
                }
                let p = read_window_or_reader(
                    r,
                    &win,
                    payload_offset,
                    el_sz as usize,
                    MAX_MKV_CUES_BYTES,
                )
                .ok_or_else(|| IndexError::unsupported("mkv_read_cues_failed"))?;
                cues_payload = Some(p);
            }
            _ => {}
        }
        cur_offset = payload_offset + el_sz;
    }

    for &sec_pos in secondary_seek_heads.iter().take(2) {
        if info_payload.is_some() && tracks_payload.is_some() && cues_payload.is_some() {
            break;
        }
        if let Ok(sh) = read_ebml_element_payload_at(
            r,
            seg_end_offset,
            seg_data_offset.saturating_add(sec_pos),
            MKV_ID_SEEK_HEAD,
            MAX_MKV_HEADER_ELEMENT_BYTES,
        ) {
            parse_mkv_seek_head(
                &sh,
                &mut seek_info_pos,
                &mut seek_tracks_pos,
                &mut seek_cues_pos,
                None,
            );
        }
    }

    if info_payload.is_none() {
        if let Some(sp) = seek_info_pos {
            info_payload = Some(read_ebml_element_payload_at(
                r,
                seg_end_offset,
                seg_data_offset.saturating_add(sp),
                MKV_ID_INFO,
                MAX_MKV_HEADER_ELEMENT_BYTES,
            )?);
        }
    }
    if tracks_payload.is_none() {
        if let Some(sp) = seek_tracks_pos {
            tracks_payload = Some(read_ebml_element_payload_at(
                r,
                seg_end_offset,
                seg_data_offset.saturating_add(sp),
                MKV_ID_TRACKS,
                MAX_MKV_HEADER_ELEMENT_BYTES,
            )?);
        }
    }
    if cues_payload.is_none() {
        if let Some(sp) = seek_cues_pos {
            cues_payload = Some(read_ebml_element_payload_at(
                r,
                seg_end_offset,
                seg_data_offset.saturating_add(sp),
                MKV_ID_CUES,
                MAX_MKV_CUES_BYTES,
            )?);
        }
    }
    if cues_payload.is_none() {
        cues_payload = Some(discover_trailing_mkv_cues(r, seg_data_offset, seg_end_offset)?);
    }

    let info_payload = info_payload.ok_or_else(|| IndexError::unsupported("mkv_missing_info"))?;
    let tracks_payload =
        tracks_payload.ok_or_else(|| IndexError::unsupported("mkv_missing_tracks"))?;
    let cues_payload = cues_payload.ok_or_else(|| IndexError::unsupported("mkv_no_cues"))?;

    let (timestamp_scale, duration_ms) = parse_mkv_info_box(&info_payload)?;
    Ok(MkvContainerMeta {
        ebml_header_raw,
        seg_data_offset,
        seg_end_offset,
        first_cluster_offset,
        info_payload,
        tracks_payload,
        cues_payload,
        timestamp_scale,
        duration_ms,
    })
}

fn validate_mkv_doc_type(data: &[u8]) -> bool {
    let mut doc_type: Option<&[u8]> = None;
    let ok = walk_ebml(data, |id, payload| {
        if id == MKV_ID_DOC_TYPE {
            doc_type = Some(payload);
        }
        true
    });
    ok && matches!(doc_type, Some(b"matroska") | Some(b"webm"))
}

fn parse_mkv_seek_head(
    data: &[u8],
    info_pos: &mut Option<u64>,
    tracks_pos: &mut Option<u64>,
    cues_pos: &mut Option<u64>,
    mut secondary_seek_heads: Option<&mut Vec<u64>>,
) {
    walk_ebml(data, |id, payload| {
        if id != MKV_ID_SEEK {
            return true;
        }
        let mut target_id = 0u32;
        let mut target_pos: Option<u64> = None;
        walk_ebml(payload, |cid, cp| {
            match cid {
                MKV_ID_SEEK_ID => {
                    if !cp.is_empty() && cp.len() <= 4 {
                        let mut v = 0u32;
                        for &b in cp {
                            v = (v << 8) | u32::from(b);
                        }
                        target_id = v;
                    }
                }
                MKV_ID_SEEK_POSITION => {
                    if let Some(v) = ebml_uint(cp) {
                        if v <= i64::MAX as u64 {
                            target_pos = Some(v);
                        }
                    }
                }
                _ => {}
            }
            true
        });
        let Some(pos) = target_pos else {
            return true;
        };
        match target_id {
            MKV_ID_INFO => {
                if info_pos.is_none() {
                    *info_pos = Some(pos);
                }
            }
            MKV_ID_TRACKS => {
                if tracks_pos.is_none() {
                    *tracks_pos = Some(pos);
                }
            }
            MKV_ID_CUES => {
                if cues_pos.is_none() {
                    *cues_pos = Some(pos);
                }
            }
            MKV_ID_SEEK_HEAD => {
                if let Some(ref mut secs) = secondary_seek_heads {
                    secs.push(pos);
                }
            }
            _ => {}
        }
        true
    });
}

fn find_subslice(haystack: &[u8], needle: &[u8], start: usize) -> Option<usize> {
    if needle.is_empty() || start + needle.len() > haystack.len() {
        return None;
    }
    haystack[start..]
        .windows(needle.len())
        .position(|w| w == needle)
        .map(|rel| start + rel)
}

fn discover_trailing_mkv_cues(
    r: &dyn IndexReader,
    seg_data_offset: u64,
    seg_end_offset: u64,
) -> Result<Vec<u8>, IndexError> {
    if seg_end_offset <= seg_data_offset {
        return Err(IndexError::unsupported("mkv_no_cues"));
    }
    let scan_start = seg_end_offset
        .saturating_sub(MKV_TRAILING_CUES_SCAN_BYTES)
        .max(seg_data_offset);
    let tail_len = (seg_end_offset - scan_start) as usize;
    let mut tail = vec![0u8; tail_len];
    r.read_exact_at(&mut tail, scan_start)
        .map_err(|_| IndexError::unsupported("mkv_no_cues"))?;

    let cues_sig = [0x1C, 0x53, 0xBB, 0x6B];
    let mut search_from = 0usize;
    while let Some(pos) = find_subslice(&tail, &cues_sig, search_from) {
        if let Some((id, el_size, hdr_len, unknown)) = read_ebml_header(&tail, pos) {
            if id == MKV_ID_CUES && !unknown && el_size > 0 {
                let abs_payload_start = scan_start + pos as u64 + hdr_len as u64;
                if abs_payload_start.checked_add(el_size).is_some_and(|e| e <= seg_end_offset) {
                    if el_size > MAX_MKV_CUES_BYTES as u64 {
                        return Err(IndexError::unsupported("mkv_cues_too_large"));
                    }
                    let payload = if pos + hdr_len + el_size as usize <= tail.len() {
                        tail[pos + hdr_len..pos + hdr_len + el_size as usize].to_vec()
                    } else {
                        let mut buf = vec![0u8; el_size as usize];
                        r.read_exact_at(&mut buf, abs_payload_start)
                            .map_err(|_| IndexError::unsupported("mkv_read_cues_failed"))?;
                        buf
                    };
                    if let Some((cid, _, _, _)) = read_ebml_header(&payload, 0) {
                        if cid == MKV_ID_CUE_POINT {
                            return Ok(payload);
                        }
                    }
                }
            }
        }
        search_from = pos + 4;
    }

    let sh_sig = [0x11, 0x4D, 0x9B, 0x74];
    search_from = 0;
    while let Some(pos) = find_subslice(&tail, &sh_sig, search_from) {
        if let Some((id, el_size, hdr_len, unknown)) = read_ebml_header(&tail, pos) {
            if id == MKV_ID_SEEK_HEAD
                && !unknown
                && el_size > 0
                && pos + hdr_len + el_size as usize <= tail.len()
            {
                let mut info_pos = None;
                let mut tracks_pos = None;
                let mut cues_pos = None;
                parse_mkv_seek_head(
                    &tail[pos + hdr_len..pos + hdr_len + el_size as usize],
                    &mut info_pos,
                    &mut tracks_pos,
                    &mut cues_pos,
                    None,
                );
                if let Some(cp) = cues_pos {
                    return read_ebml_element_payload_at(
                        r,
                        seg_end_offset,
                        seg_data_offset.saturating_add(cp),
                        MKV_ID_CUES,
                        MAX_MKV_CUES_BYTES,
                    );
                }
            }
        }
        search_from = pos + 4;
    }

    Err(IndexError::unsupported("mkv_no_cues"))
}

fn parse_mkv_info_box(data: &[u8]) -> Result<(u64, i64), IndexError> {
    let mut timestamp_scale = 1_000_000u64;
    let mut duration = 0.0f64;
    let mut has_duration = false;
    let ok = walk_ebml(data, |id, payload| {
        match id {
            MKV_ID_TIMESTAMP_SCALE => {
                let Some(v) = ebml_uint(payload) else {
                    return false;
                };
                if v == 0 {
                    return false;
                }
                timestamp_scale = v;
            }
            MKV_ID_DURATION => {
                let Some(v) = ebml_float(payload) else {
                    return false;
                };
                if !v.is_finite() || v < 0.0 {
                    return false;
                }
                duration = v;
                has_duration = true;
            }
            _ => {}
        }
        true
    });
    if !ok {
        return Err(IndexError::unsupported("mkv_invalid_info"));
    }
    let mut duration_ms = 0i64;
    if has_duration && duration > 0.0 {
        let ns = duration * (timestamp_scale as f64);
        if ns > (i64::MAX / 2) as f64 {
            return Err(IndexError::unsupported("mkv_invalid_duration"));
        }
        duration_ms = (ns / 1_000_000.0).round() as i64;
    }
    Ok((timestamp_scale, duration_ms))
}

fn parse_mkv_tracks_box_multi(
    data: &[u8],
    timestamp_scale: u64,
    video_track_idx: i32,
    audio_track_idxs: &[i32],
) -> Result<(Option<MkvTrackInfo>, Vec<MkvTrackInfo>, Vec<i32>, Vec<SubtitleTrack>), IndexError> {
    let explicit_audio = !audio_track_idxs.is_empty();
    let mut audio_slot_by_idx: HashMap<i32, usize> = HashMap::with_capacity(audio_track_idxs.len());
    for (slot, &idx) in audio_track_idxs.iter().enumerate() {
        audio_slot_by_idx.insert(idx, slot);
    }

    let mut entry_idx = 0i32;
    let mut video_track: Option<MkvTrackInfo> = None;
    let mut explicit_audio_slots: Vec<Option<MkvTrackInfo>> = if explicit_audio {
        vec![None; audio_track_idxs.len()]
    } else {
        Vec::new()
    };
    let mut auto_audios: Vec<MkvTrackInfo> = Vec::new();
    let mut auto_idxs: Vec<i32> = Vec::new();
    let mut subtitle_tracks: Vec<SubtitleTrack> = Vec::new();
    let mut parse_err: Option<IndexError> = None;

    let ok = walk_ebml(data, |id, payload| {
        if id != MKV_ID_TRACK_ENTRY {
            return true;
        }
        let cur_idx = entry_idx;
        entry_idx += 1;

        if let Some(sub) = parse_mkv_subtitle_track_entry(payload, cur_idx) {
            subtitle_tracks.push(sub);
            if cur_idx == video_track_idx {
                parse_err = Some(IndexError::unsupported("video_track_not_found"));
                return false;
            }
            if audio_slot_by_idx.contains_key(&cur_idx) {
                parse_err = Some(IndexError::unsupported("audio_track_not_found"));
                return false;
            }
            return true;
        }

        if cur_idx == video_track_idx {
            match parse_mkv_track_entry_box_ex(payload, timestamp_scale, true, false) {
                Ok(mut tr) => {
                    tr.cfg.track_id = 1;
                    video_track = Some(tr);
                }
                Err(e) => {
                    parse_err = Some(e);
                    return false;
                }
            }
            return true;
        }

        if let Some(&slot) = audio_slot_by_idx.get(&cur_idx) {
            match parse_mkv_track_entry_box_ex(payload, timestamp_scale, false, true) {
                Ok(mut tr) => {
                    tr.cfg.track_id = 1;
                    tr.cfg.language = normalize_iso639_lang(&tr.cfg.language);
                    explicit_audio_slots[slot] = Some(tr);
                }
                Err(e) => {
                    parse_err = Some(e);
                    return false;
                }
            }
            return true;
        }

        if !explicit_audio {
            if let Ok(mut tr) = parse_mkv_track_entry_box_ex(payload, timestamp_scale, false, true)
            {
                tr.cfg.track_id = 1;
                tr.cfg.language = normalize_iso639_lang(&tr.cfg.language);
                auto_audios.push(tr);
                auto_idxs.push(cur_idx);
            }
        }
        true
    });

    if let Some(e) = parse_err {
        return Err(e);
    }
    if !ok {
        return Err(IndexError::unsupported("mkv_invalid_tracks"));
    }
    if video_track_idx >= 0 && video_track.is_none() {
        return Err(IndexError::unsupported("video_track_not_found"));
    }

    let (audio_tracks, resolved_idxs) = if explicit_audio {
        let mut out = Vec::with_capacity(explicit_audio_slots.len());
        for slot in explicit_audio_slots {
            out.push(slot.ok_or_else(|| IndexError::unsupported("audio_track_not_found"))?);
        }
        (out, audio_track_idxs.to_vec())
    } else {
        (auto_audios, auto_idxs)
    };

    Ok((video_track, audio_tracks, resolved_idxs, subtitle_tracks))
}

fn parse_mkv_track_entry_box_ex(
    data: &[u8],
    timestamp_scale: u64,
    want_video: bool,
    allow_non_cmaf_audio: bool,
) -> Result<MkvTrackInfo, IndexError> {
    let mut track_number = 0u64;
    let mut track_type = 0u64;
    let mut default_dur_ns = 0u64;
    let mut track_name = String::new();
    let mut language = String::new();
    let mut lang_bcp47 = String::new();
    let mut codec_id = String::new();
    let mut codec_private: Vec<u8> = Vec::new();
    let mut video_payload: &[u8] = &[];
    let mut audio_payload: &[u8] = &[];
    let mut dv_config_box_type = String::new();
    let mut dv_config_payload: Vec<u8> = Vec::new();
    let mut content_encoding_reason: Option<&'static str> = None;

    let ok = walk_ebml(data, |id, payload| {
        match id {
            MKV_ID_CONTENT_ENCODINGS => {
                let reason = classify_mkv_content_encodings(payload);
                content_encoding_reason = Some(reason);
                if want_video || !allow_non_cmaf_audio || reason == "mkv_encrypted" {
                    return false;
                }
            }
            MKV_ID_BLOCK_ADD_MAPPING => {
                if let Some((box_type, dv_data)) = parse_mkv_block_add_mapping_dv(payload) {
                    dv_config_box_type = box_type.to_string();
                    dv_config_payload = dv_data;
                }
            }
            MKV_ID_TRACK_NUMBER => {
                if let Some(v) = ebml_uint(payload) {
                    track_number = v;
                }
            }
            MKV_ID_TRACK_TYPE => {
                if let Some(v) = ebml_uint(payload) {
                    track_type = v;
                }
            }
            MKV_ID_DEFAULT_DURATION => {
                if let Some(v) = ebml_uint(payload) {
                    default_dur_ns = v;
                }
            }
            MKV_ID_TRACK_NAME => {
                track_name = String::from_utf8_lossy(payload)
                    .trim_end_matches('\0')
                    .to_string();
            }
            MKV_ID_LANGUAGE => {
                language = String::from_utf8_lossy(payload).into_owned();
            }
            MKV_ID_LANGUAGE_BCP47 => {
                lang_bcp47 = String::from_utf8_lossy(payload).into_owned();
            }
            MKV_ID_CODEC_ID => {
                codec_id = String::from_utf8_lossy(payload).into_owned();
            }
            MKV_ID_CODEC_PRIVATE => {
                codec_private = payload.to_vec();
            }
            MKV_ID_VIDEO => video_payload = payload,
            MKV_ID_AUDIO => audio_payload = payload,
            _ => {}
        }
        true
    });

    if let Some(reason) = content_encoding_reason {
        if want_video || !allow_non_cmaf_audio || reason == "mkv_encrypted" {
            return Err(IndexError::unsupported(reason));
        }
    }
    if !ok || track_number == 0 || codec_id.is_empty() {
        return Err(IndexError::unsupported("mkv_invalid_track_entry"));
    }

    let lang = if lang_bcp47.len() == 3 {
        lang_bcp47
    } else {
        language
    };

    if want_video {
        if track_type != 1 {
            return Err(IndexError::unsupported("video_track_not_found"));
        }
        let mut pixel_w = 0u16;
        let mut pixel_h = 0u16;
        let mut color_info: Option<ColorInfo> = None;
        let mut mastering_display: Vec<u8> = Vec::new();
        let mut content_light_level: Vec<u8> = Vec::new();

        if !video_payload.is_empty() {
            walk_ebml(video_payload, |vid, vp| {
                match vid {
                    MKV_ID_PIXEL_WIDTH => {
                        if let Some(v) = ebml_uint(vp) {
                            if v > 0 && v <= 65535 {
                                pixel_w = v as u16;
                            }
                        }
                    }
                    MKV_ID_PIXEL_HEIGHT => {
                        if let Some(v) = ebml_uint(vp) {
                            if v > 0 && v <= 65535 {
                                pixel_h = v as u16;
                            }
                        }
                    }
                    MKV_ID_COLOUR => {
                        let mut ci = ColorInfo {
                            colour_primaries: 0,
                            transfer_characteristics: 0,
                            matrix_coefficients: 0,
                            full_range: false,
                        };
                        let mut has_any = false;
                        let mut max_cll = 0u64;
                        let mut max_fall = 0u64;
                        let mut has_cll = false;
                        walk_ebml(vp, |cid, cp| {
                            match cid {
                                MKV_ID_PRIMARIES => {
                                    if let Some(v) = ebml_uint(cp) {
                                        ci.colour_primaries = v as u16;
                                        has_any = true;
                                    }
                                }
                                MKV_ID_TRANSFER_CHARS => {
                                    if let Some(v) = ebml_uint(cp) {
                                        ci.transfer_characteristics = v as u16;
                                        has_any = true;
                                    }
                                }
                                MKV_ID_MATRIX_COEFFS => {
                                    if let Some(v) = ebml_uint(cp) {
                                        ci.matrix_coefficients = v as u16;
                                        has_any = true;
                                    }
                                }
                                MKV_ID_COLOR_RANGE => {
                                    if let Some(v) = ebml_uint(cp) {
                                        ci.full_range = v == 2;
                                        has_any = true;
                                    }
                                }
                                MKV_ID_MAX_CLL => {
                                    if let Some(v) = ebml_uint(cp) {
                                        max_cll = v;
                                        has_cll = true;
                                    }
                                }
                                MKV_ID_MAX_FALL => {
                                    if let Some(v) = ebml_uint(cp) {
                                        max_fall = v;
                                        has_cll = true;
                                    }
                                }
                                MKV_ID_MASTERING_METADATA => {
                                    if let Some(mdcv) = parse_mkv_mastering_metadata(cp) {
                                        mastering_display = mdcv;
                                    }
                                }
                                _ => {}
                            }
                            true
                        });
                        if has_any {
                            color_info = Some(ci);
                        }
                        if has_cll && (max_cll > 0 || max_fall > 0) {
                            let mut clli = vec![0u8; 4];
                            clli[0..2].copy_from_slice(
                                &(max_cll.min(u64::from(u16::MAX)) as u16).to_be_bytes(),
                            );
                            clli[2..4].copy_from_slice(
                                &(max_fall.min(u64::from(u16::MAX)) as u16).to_be_bytes(),
                            );
                            content_light_level = clli;
                        }
                    }
                    _ => {}
                }
                true
            });
        }

        let mut video_ts = 90_000u32;
        if timestamp_scale > 0 && 1_000_000_000 % timestamp_scale == 0 {
            let cand = 1_000_000_000 / timestamp_scale;
            if (1000..=1_000_000).contains(&cand) {
                video_ts = cand as u32;
            }
        }

        let mut cfg = TrackConfig {
            timescale: video_ts,
            language: lang,
            width: pixel_w,
            height: pixel_h,
            color_info,
            mastering_display,
            content_light_level,
            dv_config_box_type,
            dv_config: dv_config_payload,
            codec_config: codec_private,
            ..TrackConfig::default()
        };

        match codec_id.as_str() {
            "V_MPEG4/ISO/AVC" => {
                if cfg.codec_config.len() < 7 || cfg.codec_config[0] != 1 {
                    return Err(IndexError::unsupported("h264_invalid_avcc"));
                }
                cfg.codec = Codec::H264;
                cfg.nal_length_size = usize::from(cfg.codec_config[4] & 0x03) + 1;
            }
            "V_MPEGH/ISO/HEVC" => {
                if cfg.codec_config.len() < 23 || cfg.codec_config[0] != 1 {
                    return Err(IndexError::unsupported("hevc_invalid_hvcc"));
                }
                cfg.codec = Codec::Hevc;
                cfg.nal_length_size = usize::from(cfg.codec_config[21] & 0x03) + 1;
                if !cfg.dv_config.is_empty() {
                    cfg.sample_entry_type = "dvh1".to_string();
                }
            }
            "V_AV1" => {
                if cfg.codec_config.len() < 4 || cfg.codec_config[0] != 0x81 {
                    return Err(IndexError::unsupported("av1_invalid_av1c"));
                }
                cfg.codec = Codec::Av1;
                if !cfg.dv_config.is_empty() {
                    cfg.sample_entry_type = "dav1".to_string();
                }
            }
            _ => return Err(IndexError::unsupported("mkv_unsupported_video_codec")),
        }

        if cfg.width == 0 || cfg.height == 0 {
            return Err(IndexError::unsupported("mkv_missing_video_dimensions"));
        }

        return Ok(MkvTrackInfo {
            cfg,
            track_number,
            default_dur_ns,
            need_frame_config: false,
            codec_id,
            title: track_name,
            cmaf_muxable: true,
        });
    }

    if track_type != 2 {
        return Err(IndexError::unsupported("audio_track_not_found"));
    }

    let mut sample_rate = 0.0f64;
    let mut out_sample_rate = 0.0f64;
    let mut channels = 1u16;
    let mut bit_depth = 0u16;
    if !audio_payload.is_empty() {
        walk_ebml(audio_payload, |aid, ap| {
            match aid {
                MKV_ID_SAMPLING_FREQ => {
                    if let Some(v) = ebml_float(ap) {
                        if v > 0.0 {
                            sample_rate = v;
                        }
                    }
                }
                MKV_ID_OUTPUT_SAMPLING_FREQ => {
                    if let Some(v) = ebml_float(ap) {
                        if v > 0.0 {
                            out_sample_rate = v;
                        }
                    }
                }
                MKV_ID_CHANNELS => {
                    if let Some(v) = ebml_uint(ap) {
                        if v > 0 && v <= 64 {
                            channels = v as u16;
                        }
                    }
                }
                MKV_ID_BIT_DEPTH => {
                    if let Some(v) = ebml_uint(ap) {
                        if v > 0 && v <= 64 {
                            bit_depth = v as u16;
                        }
                    }
                }
                _ => {}
            }
            true
        });
    }
    if out_sample_rate > 0.0 {
        sample_rate = out_sample_rate;
    }
    let sr = sample_rate.round() as u32;

    let mut cfg = TrackConfig {
        language: lang,
        sample_rate: sr,
        channels,
        sample_size: bit_depth,
        ..TrackConfig::default()
    };
    let mut need_frame_config = false;
    let mut cmaf_muxable = content_encoding_reason.is_none();

    if cmaf_muxable {
        match codec_id.as_str() {
            "A_AAC" => {
                cfg.codec = Codec::Aac;
                if codec_private.len() < 2 {
                    if !allow_non_cmaf_audio {
                        return Err(IndexError::unsupported("aac_invalid_config"));
                    }
                    cmaf_muxable = false;
                } else {
                    cfg.codec_config = codec_private;
                }
            }
            "A_AAC/MPEG4/LC"
            | "A_AAC/MPEG2/LC"
            | "A_AAC/MPEG4/MAIN"
            | "A_AAC/MPEG2/MAIN"
            | "A_AAC/MPEG4/SBR" => {
                cfg.codec = Codec::Aac;
                if codec_private.len() >= 2 {
                    cfg.codec_config = codec_private;
                } else {
                    let obj_type = match codec_id.as_str() {
                        "A_AAC/MPEG4/MAIN" | "A_AAC/MPEG2/MAIN" => 1,
                        "A_AAC/MPEG4/SBR" => 5,
                        _ => 2,
                    };
                    match synthesize_aac_asc(obj_type, sr as i32, i32::from(channels)) {
                        Ok(asc) => cfg.codec_config = asc,
                        Err(e) => {
                            if !allow_non_cmaf_audio {
                                return Err(e);
                            }
                            cmaf_muxable = false;
                        }
                    }
                }
            }
            "A_OPUS" => {
                cfg.codec = Codec::Opus;
                match opus_head_to_dops(&codec_private) {
                    Ok(dops) => {
                        cfg.sample_rate = 48000;
                        cfg.channels = u16::from(dops[1]);
                        cfg.codec_config = dops;
                    }
                    Err(e) => {
                        if !allow_non_cmaf_audio {
                            return Err(e);
                        }
                        cmaf_muxable = false;
                    }
                }
            }
            "A_FLAC" => {
                cfg.codec = Codec::Flac;
                match build_dfla_payload(&codec_private) {
                    Ok(dfla) => {
                        if let Some((fsr, fch, fbd)) = parse_flac_metadata(&dfla) {
                            cfg.sample_rate = fsr;
                            cfg.channels = fch;
                            cfg.sample_size = fbd;
                        }
                        cfg.codec_config = dfla;
                    }
                    Err(e) => {
                        if !allow_non_cmaf_audio {
                            return Err(e);
                        }
                        cmaf_muxable = false;
                    }
                }
            }
            "A_AC3" => {
                cfg.codec = Codec::Ac3;
                if codec_private.len() >= 3 {
                    cfg.codec_config = codec_private[..3].to_vec();
                } else {
                    need_frame_config = true;
                }
            }
            "A_EAC3" => {
                cfg.codec = Codec::Eac3;
                if codec_private.len() >= 5 {
                    cfg.codec_config = codec_private;
                } else {
                    need_frame_config = true;
                }
            }
            _ => {
                if !allow_non_cmaf_audio {
                    return Err(IndexError::unsupported("mkv_unsupported_audio_codec"));
                }
                cmaf_muxable = false;
                cfg.codec = map_mkv_non_cmaf_audio_codec(&codec_id);
            }
        }
    } else {
        cfg.codec = map_mkv_non_cmaf_audio_codec(&codec_id);
    }

    cfg.timescale = if cfg.sample_rate > 0 {
        cfg.sample_rate
    } else {
        48000
    };

    Ok(MkvTrackInfo {
        cfg,
        track_number,
        default_dur_ns,
        need_frame_config: need_frame_config && cmaf_muxable,
        codec_id,
        title: track_name,
        cmaf_muxable,
    })
}

fn map_mkv_non_cmaf_audio_codec(codec_id: &str) -> Codec {
    let upper = codec_id.trim().to_ascii_uppercase();
    if upper == "A_TRUEHD" || upper.starts_with("A_TRUEHD/") || upper == "A_MLP" {
        Codec::TrueHd
    } else if upper == "A_DTS" || upper.starts_with("A_DTS/") {
        Codec::Dts
    } else if upper.starts_with("A_PCM") {
        Codec::Pcm
    } else if upper == "A_VORBIS" {
        Codec::Vorbis
    } else if upper == "A_MPEG/L3" {
        Codec::Mp3
    } else if upper == "A_MPEG/L2" || upper == "A_MPEG/L1" {
        Codec::Mp2
    } else if upper == "A_AC3" {
        Codec::Ac3
    } else if upper == "A_EAC3" {
        Codec::Eac3
    } else if upper == "A_AAC" || upper.starts_with("A_AAC/") {
        Codec::Aac
    } else if upper == "A_OPUS" {
        Codec::Opus
    } else if upper == "A_FLAC" {
        Codec::Flac
    } else {
        Codec::Other
    }
}

fn parse_mkv_subtitle_track_entry(data: &[u8], container_idx: i32) -> Option<SubtitleTrack> {
    let mut track_number = 0u64;
    let mut track_type = 0u64;
    let mut default_dur_ns = 0u64;
    let mut track_name = String::new();
    let mut language = String::new();
    let mut lang_bcp47 = String::new();
    let mut codec_id = String::new();
    let mut codec_private = Vec::new();
    let mut is_default = false;
    let mut is_forced = false;

    let ok = walk_ebml(data, |id, payload| {
        match id {
            MKV_ID_TRACK_NUMBER => {
                if let Some(v) = ebml_uint(payload) {
                    track_number = v;
                }
            }
            MKV_ID_TRACK_TYPE => {
                if let Some(v) = ebml_uint(payload) {
                    track_type = v;
                }
            }
            MKV_ID_DEFAULT_DURATION => {
                if let Some(v) = ebml_uint(payload) {
                    default_dur_ns = v;
                }
            }
            MKV_ID_TRACK_NAME => {
                track_name = String::from_utf8_lossy(payload)
                    .trim_end_matches('\0')
                    .to_string();
            }
            MKV_ID_LANGUAGE => language = String::from_utf8_lossy(payload).into_owned(),
            MKV_ID_LANGUAGE_BCP47 => lang_bcp47 = String::from_utf8_lossy(payload).into_owned(),
            MKV_ID_CODEC_ID => {
                codec_id = String::from_utf8_lossy(payload)
                    .trim_end_matches('\0')
                    .to_string();
            }
            MKV_ID_CODEC_PRIVATE => codec_private = payload.to_vec(),
            MKV_ID_FLAG_DEFAULT => {
                if let Some(v) = ebml_uint(payload) {
                    is_default = v != 0;
                }
            }
            MKV_ID_FLAG_FORCED => {
                if let Some(v) = ebml_uint(payload) {
                    is_forced = v != 0;
                }
            }
            _ => {}
        }
        true
    });

    if !ok || track_type != 17 || track_number == 0 || codec_id.is_empty() {
        return None;
    }
    let lang = if lang_bcp47.len() == 3 {
        lang_bcp47
    } else {
        language
    };
    Some(SubtitleTrack {
        container_track_index: container_idx,
        track_number,
        codec_id,
        language: normalize_iso639_lang(&lang),
        title: track_name,
        codec_private,
        default_duration_ns: default_dur_ns,
        is_default,
        is_forced,
    })
}

fn classify_mkv_content_encodings(data: &[u8]) -> &'static str {
    let mut has_encryption = false;
    let mut has_compression = false;
    let mut has_any = false;

    let ok = walk_ebml(data, |id, payload| {
        if id != MKV_ID_CONTENT_ENCODING {
            return true;
        }
        has_any = true;
        let mut enc_type = 0u64;
        let mut saw_type = false;
        let mut saw_comp = false;
        let mut saw_enc = false;
        if !walk_ebml(payload, |cid, cp| {
            match cid {
                MKV_ID_CONTENT_ENCODING_TYPE => {
                    if let Some(v) = ebml_uint(cp) {
                        enc_type = v;
                        saw_type = true;
                    }
                }
                MKV_ID_CONTENT_COMPRESSION => saw_comp = true,
                MKV_ID_CONTENT_ENCRYPTION => saw_enc = true,
                _ => {}
            }
            true
        }) {
            return false;
        }
        if saw_enc || (saw_type && enc_type == 1) {
            has_encryption = true;
        } else if saw_comp || (saw_type && enc_type == 0) {
            has_compression = true;
        } else {
            has_compression = true;
        }
        true
    });

    if !ok || !has_any || has_encryption {
        "mkv_encrypted"
    } else if has_compression {
        "mkv_compressed_track"
    } else {
        "mkv_encrypted"
    }
}

fn parse_mkv_mastering_metadata(data: &[u8]) -> Option<Vec<u8>> {
    let (mut rx, mut ry, mut gx, mut gy, mut bx, mut by, mut wx, mut wy) =
        (0.0, 0.0, 0.0, 0.0, 0.0, 0.0, 0.0, 0.0);
    let (mut lum_max, mut lum_min) = (0.0, 0.0);
    let mut has_any = false;

    walk_ebml(data, |id, p| {
        let Some(v) = ebml_float(p) else {
            return true;
        };
        if !v.is_finite() {
            return true;
        }
        match id {
            MKV_ID_PRIMARY_RX => {
                rx = v;
                has_any = true;
            }
            MKV_ID_PRIMARY_RY => {
                ry = v;
                has_any = true;
            }
            MKV_ID_PRIMARY_GX => {
                gx = v;
                has_any = true;
            }
            MKV_ID_PRIMARY_GY => {
                gy = v;
                has_any = true;
            }
            MKV_ID_PRIMARY_BX => {
                bx = v;
                has_any = true;
            }
            MKV_ID_PRIMARY_BY => {
                by = v;
                has_any = true;
            }
            MKV_ID_WHITE_POINT_X => {
                wx = v;
                has_any = true;
            }
            MKV_ID_WHITE_POINT_Y => {
                wy = v;
                has_any = true;
            }
            MKV_ID_LUMINANCE_MAX => {
                lum_max = v;
                has_any = true;
            }
            MKV_ID_LUMINANCE_MIN => {
                lum_min = v;
                has_any = true;
            }
            _ => {}
        }
        true
    });

    if !has_any {
        return None;
    }

    let scale_chroma = |v: f64| -> u16 {
        if v <= 0.0 {
            return 0;
        }
        (v * 50_000.0).round().min(f64::from(u16::MAX)) as u16
    };
    let scale_lum = |v: f64| -> u32 {
        if v <= 0.0 {
            return 0;
        }
        (v * 10_000.0).round().min(f64::from(u32::MAX)) as u32
    };

    let mut mdcv = vec![0u8; 24];
    mdcv[0..2].copy_from_slice(&scale_chroma(gx).to_be_bytes());
    mdcv[2..4].copy_from_slice(&scale_chroma(gy).to_be_bytes());
    mdcv[4..6].copy_from_slice(&scale_chroma(bx).to_be_bytes());
    mdcv[6..8].copy_from_slice(&scale_chroma(by).to_be_bytes());
    mdcv[8..10].copy_from_slice(&scale_chroma(rx).to_be_bytes());
    mdcv[10..12].copy_from_slice(&scale_chroma(ry).to_be_bytes());
    mdcv[12..14].copy_from_slice(&scale_chroma(wx).to_be_bytes());
    mdcv[14..16].copy_from_slice(&scale_chroma(wy).to_be_bytes());
    mdcv[16..20].copy_from_slice(&scale_lum(lum_max).to_be_bytes());
    mdcv[20..24].copy_from_slice(&scale_lum(lum_min).to_be_bytes());
    Some(mdcv)
}

fn parse_mkv_block_add_mapping_dv(data: &[u8]) -> Option<(&'static str, Vec<u8>)> {
    let mut id_type = 0u64;
    let mut extra: &[u8] = &[];
    walk_ebml(data, |id, p| {
        match id {
            MKV_ID_BLOCK_ADD_ID_TYPE => {
                if let Some(v) = ebml_uint(p) {
                    id_type = v;
                }
            }
            MKV_ID_BLOCK_ADD_ID_EXTRA_DATA => extra = p,
            _ => {}
        }
        true
    });
    if extra.len() < 4 {
        return None;
    }
    match id_type {
        0x6476_6343 => Some(("dvcC", extra.to_vec())),
        0x6476_7643 => Some(("dvvC", extra.to_vec())),
        0x6476_7743 => Some(("dvwC", extra.to_vec())),
        _ => None,
    }
}

fn parse_mkv_cues_box(
    data: &[u8],
    seg_data_offset: u64,
    seg_end_offset: u64,
    timestamp_scale: u64,
    target_track: u64,
) -> Result<Vec<MkvCueEntry>, IndexError> {
    let mut cues: Vec<MkvCueEntry> = Vec::new();
    let ok = walk_ebml(data, |id, payload| {
        if id != MKV_ID_CUE_POINT {
            return true;
        }
        let mut cue_time = 0u64;
        let mut has_time = false;
        let mut cluster_pos: Option<u64> = None;
        let mut matched_track = false;
        let mut fallback_cluster_pos: Option<u64> = None;

        walk_ebml(payload, |cid, cp| {
            match cid {
                MKV_ID_CUE_TIME => {
                    if let Some(v) = ebml_uint(cp) {
                        cue_time = v;
                        has_time = true;
                    }
                }
                MKV_ID_CUE_TRACK_POSITIONS => {
                    let mut c_track = 0u64;
                    let mut c_pos: Option<u64> = None;
                    walk_ebml(cp, |pid, pp| {
                        match pid {
                            MKV_ID_CUE_TRACK => {
                                if let Some(v) = ebml_uint(pp) {
                                    c_track = v;
                                }
                            }
                            MKV_ID_CUE_CLUSTER_POSITION => {
                                if let Some(v) = ebml_uint(pp) {
                                    if v <= i64::MAX as u64 {
                                        c_pos = Some(v);
                                    }
                                }
                            }
                            _ => {}
                        }
                        true
                    });
                    if let Some(p) = c_pos {
                        if fallback_cluster_pos.is_none() {
                            fallback_cluster_pos = Some(p);
                        }
                        if c_track == target_track {
                            cluster_pos = Some(p);
                            matched_track = true;
                        }
                    }
                }
                _ => {}
            }
            true
        });

        if !has_time {
            return true;
        }
        let chosen_pos = if matched_track {
            cluster_pos
        } else if target_track == 0 {
            fallback_cluster_pos
        } else {
            None
        };
        let Some(cp) = chosen_pos else {
            return true;
        };
        let abs_off = seg_data_offset.saturating_add(cp);
        if abs_off >= seg_end_offset {
            return true;
        }
        cues.push(MkvCueEntry {
            cue_time: cue_time as i64,
            time_ms: mkv_time_to_ms(cue_time as i64, timestamp_scale),
            cluster_offset: abs_off as i64,
        });
        true
    });

    if !ok {
        return Err(IndexError::unsupported("mkv_invalid_cues"));
    }
    if cues.is_empty() {
        return Err(IndexError::unsupported("mkv_no_cues"));
    }

    cues.sort_by(|a, b| {
        a.cue_time
            .cmp(&b.cue_time)
            .then_with(|| a.cluster_offset.cmp(&b.cluster_offset))
    });

    let mut dedup: Vec<MkvCueEntry> = Vec::with_capacity(cues.len());
    for c in cues {
        if dedup.last().is_some_and(|prev| prev.cluster_offset == c.cluster_offset) {
            continue;
        }
        dedup.push(c);
    }
    Ok(dedup)
}

fn decode_mkv_block<'a>(block: &'a [u8]) -> Result<MkvDecodedBlock<'a>, IndexError> {
    let Some((t_num, t_len, unknown)) = read_ebml_size(block, 0) else {
        return Err(IndexError::unsupported("mkv_invalid_block_header"));
    };
    if unknown || t_num == 0 || t_len + 3 > block.len() {
        return Err(IndexError::unsupported("mkv_invalid_block_header"));
    }
    let flags = block[t_len + 2];
    let lacing = (flags >> 1) & 0x03;
    let mut pos = t_len + 3;

    let frames = match lacing {
        0 => vec![&block[pos..]],
        1 => {
            if pos >= block.len() {
                return Err(IndexError::unsupported("mkv_truncated_xiph_lacing"));
            }
            let num_frames = usize::from(block[pos]) + 1;
            pos += 1;
            let mut sizes = vec![0usize; num_frames];
            let mut total_prefix = 0usize;
            for sz_slot in sizes.iter_mut().take(num_frames - 1) {
                let mut sz = 0usize;
                loop {
                    if pos >= block.len() {
                        return Err(IndexError::unsupported("mkv_truncated_xiph_lacing"));
                    }
                    let b = usize::from(block[pos]);
                    pos += 1;
                    sz += b;
                    if b < 0xFF {
                        break;
                    }
                }
                *sz_slot = sz;
                total_prefix += sz;
            }
            let rem = block.len() - pos;
            if total_prefix > rem {
                return Err(IndexError::unsupported("mkv_invalid_xiph_lacing"));
            }
            sizes[num_frames - 1] = rem - total_prefix;
            let mut out = Vec::with_capacity(num_frames);
            for sz in sizes {
                out.push(&block[pos..pos + sz]);
                pos += sz;
            }
            out
        }
        2 => {
            if pos >= block.len() {
                return Err(IndexError::unsupported("mkv_truncated_fixed_lacing"));
            }
            let num_frames = usize::from(block[pos]) + 1;
            pos += 1;
            let rem = block.len() - pos;
            if rem % num_frames != 0 {
                return Err(IndexError::unsupported("mkv_invalid_fixed_lacing"));
            }
            let frame_size = rem / num_frames;
            let mut out = Vec::with_capacity(num_frames);
            for _ in 0..num_frames {
                out.push(&block[pos..pos + frame_size]);
                pos += frame_size;
            }
            out
        }
        3 => {
            if pos >= block.len() {
                return Err(IndexError::unsupported("mkv_truncated_ebml_lacing"));
            }
            let num_frames = usize::from(block[pos]) + 1;
            pos += 1;
            let mut sizes = vec![0usize; num_frames];
            let Some((first_sz, n_bytes, unk)) = read_ebml_size(block, pos) else {
                return Err(IndexError::unsupported("mkv_invalid_ebml_lacing"));
            };
            if unk {
                return Err(IndexError::unsupported("mkv_invalid_ebml_lacing"));
            }
            pos += n_bytes;
            sizes[0] = first_sz as usize;
            let mut prev_sz = first_sz as i64;
            let mut total_prefix = first_sz as i64;
            for sz_slot in sizes.iter_mut().take(num_frames - 1).skip(1) {
                let Some((delta, d_bytes)) = read_ebml_signed_vint(block, pos) else {
                    return Err(IndexError::unsupported("mkv_invalid_ebml_lacing"));
                };
                pos += d_bytes;
                let cur_sz = prev_sz + delta;
                if cur_sz < 0 {
                    return Err(IndexError::unsupported("mkv_negative_ebml_lacing_size"));
                }
                *sz_slot = cur_sz as usize;
                prev_sz = cur_sz;
                total_prefix += cur_sz;
            }
            let rem = (block.len() - pos) as i64;
            if total_prefix > rem {
                return Err(IndexError::unsupported("mkv_invalid_ebml_lacing"));
            }
            sizes[num_frames - 1] = (rem - total_prefix) as usize;
            let mut out = Vec::with_capacity(num_frames);
            for sz in sizes {
                out.push(&block[pos..pos + sz]);
                pos += sz;
            }
            out
        }
        _ => return Err(IndexError::unsupported("mkv_unknown_lacing")),
    };

    Ok(MkvDecodedBlock {
        track_number: t_num,
        frames,
    })
}

fn populate_mkv_audio_config_from_cluster(
    r: &dyn IndexReader,
    seg_end_offset: u64,
    cluster_off: u64,
    audio: &mut MkvTrackInfo,
) -> Result<(), IndexError> {
    if cluster_off >= seg_end_offset {
        return Err(IndexError::unsupported("mkv_missing_audio_frame"));
    }
    let read_len = ((seg_end_offset - cluster_off) as usize).min(256 << 10);
    let mut buf = vec![0u8; read_len];
    r.read_exact_at(&mut buf, cluster_off)
        .map_err(|_| IndexError::unsupported("mkv_read_cluster_failed"))?;

    let Some((id, _, hdr_len, _)) = read_ebml_header(&buf, 0) else {
        return Err(IndexError::unsupported("mkv_invalid_cluster"));
    };
    if id != MKV_ID_CLUSTER {
        return Err(IndexError::unsupported("mkv_invalid_cluster"));
    }

    let mut first_frame: Option<Vec<u8>> = None;
    let mut pos = hdr_len;
    while pos < buf.len() && first_frame.is_none() {
        let Some((cid, csz, chl, cunk)) = read_ebml_header(&buf, pos) else {
            break;
        };
        if cunk {
            break;
        }
        let p_start = pos + chl;
        let p_end = p_start.saturating_add(csz as usize);
        if p_end > buf.len() {
            break;
        }
        match cid {
            MKV_ID_SIMPLE_BLOCK => {
                if let Ok(blk) = decode_mkv_block(&buf[p_start..p_end]) {
                    if blk.track_number == audio.track_number && !blk.frames.is_empty() {
                        first_frame = Some(blk.frames[0].to_vec());
                    }
                }
            }
            MKV_ID_BLOCK_GROUP => {
                walk_ebml(&buf[p_start..p_end], |bid, bp| {
                    if bid == MKV_ID_BLOCK && first_frame.is_none() {
                        if let Ok(blk) = decode_mkv_block(bp) {
                            if blk.track_number == audio.track_number && !blk.frames.is_empty() {
                                first_frame = Some(blk.frames[0].to_vec());
                            }
                        }
                    }
                    true
                });
            }
            _ => {}
        }
        pos = p_end;
    }

    let frame = first_frame.ok_or_else(|| IndexError::unsupported("mkv_missing_audio_frame"))?;
    match audio.cfg.codec {
        Codec::Ac3 => {
            let (dac3, sr, ch) = synthesize_dac3_from_frame(&frame)?;
            audio.cfg.codec_config = dac3;
            audio.cfg.sample_rate = sr;
            audio.cfg.timescale = sr;
            audio.cfg.channels = ch;
        }
        Codec::Eac3 => {
            let (dec3, sr, ch) = synthesize_dec3_from_frame(&frame)?;
            audio.cfg.codec_config = dec3;
            audio.cfg.sample_rate = sr;
            audio.cfg.timescale = sr;
            audio.cfg.channels = ch;
        }
        _ => {}
    }
    audio.need_frame_config = false;
    Ok(())
}

fn build_mkv_raw_header(
    ebml_header_raw: &[u8],
    info_payload: &[u8],
    tracks_payload: &[u8],
) -> Vec<u8> {
    let mut out =
        Vec::with_capacity(ebml_header_raw.len() + 12 + info_payload.len() + tracks_payload.len() + 32);
    out.extend_from_slice(ebml_header_raw);
    out.extend_from_slice(&[
        0x18, 0x53, 0x80, 0x67, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF,
    ]);
    append_ebml_element(&mut out, MKV_ID_INFO, info_payload);
    append_ebml_element(&mut out, MKV_ID_TRACKS, tracks_payload);
    out
}

fn compute_mkv_gop_reorder(pts: &[i64]) -> (usize, i64) {
    let n = pts.len();
    if n < 2 {
        return (0, 0);
    }
    if pts.windows(2).all(|w| w[1] >= w[0]) {
        return (0, 0);
    }
    let mut ranked: Vec<(i64, usize)> = pts.iter().enumerate().map(|(i, &p)| (p, i)).collect();
    ranked.sort_by_key(|&(p, _)| p);
    let mut max_reorder = 0usize;
    let mut max_shift = 0i64;
    for (r, &(d, orig_idx)) in ranked.iter().enumerate() {
        let disp = r.abs_diff(orig_idx);
        if disp > max_reorder {
            max_reorder = disp;
        }
        let shift = d - pts[r];
        if shift > max_shift {
            max_shift = shift;
        }
    }
    (max_reorder, max_shift)
}

struct MkvBlockHeader {
    track_number: u64,
    relative_ts: i16,
    keyframe: bool,
    frame_count: usize,
}

/// Small stack-backed sliding window for header-only EBML cluster traversal.
/// Adjacent metadata/header elements hit the 64-byte window with zero extra reads,
/// while large video/audio frame payloads are skipped directly by offset without
/// reading their bytes.
struct HeaderSkipWindow<'a> {
    r: &'a dyn IndexReader,
    limit: u64,
    buf_start: u64,
    buf_len: usize,
    buf: [u8; 64],
}

impl<'a> HeaderSkipWindow<'a> {
    fn new(r: &'a dyn IndexReader, limit: u64) -> Self {
        Self {
            r,
            limit,
            buf_start: 0,
            buf_len: 0,
            buf: [0u8; 64],
        }
    }

    fn peek(&mut self, offset: u64, max_len: usize) -> Option<&[u8]> {
        if offset >= self.limit || max_len == 0 {
            return None;
        }
        let need = (self.limit - offset).min(max_len as u64) as usize;
        let buf_end = self.buf_start.saturating_add(self.buf_len as u64);
        if offset >= self.buf_start && offset.saturating_add(need as u64) <= buf_end {
            let rel = (offset - self.buf_start) as usize;
            return Some(&self.buf[rel..rel + need]);
        }
        let read_len = (self.limit - offset).min(self.buf.len() as u64) as usize;
        if read_len < need {
            return None;
        }
        self.r.read_exact_at(&mut self.buf[..read_len], offset).ok()?;
        self.buf_start = offset;
        self.buf_len = read_len;
        Some(&self.buf[..need])
    }

    fn read_ebml_header(&mut self, offset: u64) -> Option<(u32, u64, usize, bool)> {
        if offset >= self.limit {
            return None;
        }
        let buf_end = self.buf_start.saturating_add(self.buf_len as u64);
        if offset >= self.buf_start && offset < buf_end {
            let rel = (offset - self.buf_start) as usize;
            if let Some(hdr) = read_ebml_header(&self.buf[rel..self.buf_len], 0) {
                return Some(hdr);
            }
        }
        let slice = self.peek(offset, 12)?;
        read_ebml_header(slice, 0)
    }
}

fn decode_mkv_block_header_only(
    win: &mut HeaderSkipWindow<'_>,
    payload_off: u64,
    payload_len: u64,
    is_simple_block: bool,
) -> Option<MkvBlockHeader> {
    if payload_len < 4 {
        return None;
    }
    let peek_len = payload_len.min(12) as usize;
    let data = win.peek(payload_off, peek_len)?;
    let (t_num, t_len, unknown) = read_ebml_size(data, 0)?;
    if unknown || t_num == 0 || (t_len + 3) as u64 > payload_len || t_len + 3 > data.len() {
        return None;
    }
    let rel_ts = i16::from_be_bytes([data[t_len], data[t_len + 1]]);
    let flags = data[t_len + 2];
    let lacing = (flags >> 1) & 0x03;
    let keyframe = is_simple_block && (flags & 0x80) != 0;
    let frame_count = if lacing == 0 {
        1
    } else {
        let count_pos = t_len + 3;
        if (count_pos as u64) >= payload_len || count_pos >= data.len() {
            return None;
        }
        usize::from(data[count_pos]) + 1
    };
    Some(MkvBlockHeader {
        track_number: t_num,
        relative_ts: rel_ts,
        keyframe,
        frame_count,
    })
}

fn compute_mkv_global_video_reorder(
    r: &dyn IndexReader,
    seg_end_offset: u64,
    timestamp_scale: u64,
    video: Option<&MkvTrackInfo>,
    cues: &[MkvCueEntry],
) -> (usize, i64) {
    let Some(video) = video else {
        return (0, 0);
    };
    if cues.is_empty() || timestamp_scale == 0 {
        return (0, 0);
    }

    const MAX_SAMPLED_CUES: usize = 16;
    const MAX_FRAMES_PER_SAMPLE_CUE: usize = 96;

    let mut sample_indices = Vec::new();
    if cues.len() <= MAX_SAMPLED_CUES {
        sample_indices.extend(0..cues.len());
    } else {
        let mut last_idx = usize::MAX;
        for i in 0..MAX_SAMPLED_CUES {
            let idx = (i * (cues.len() - 1)) / (MAX_SAMPLED_CUES - 1);
            if idx != last_idx {
                sample_indices.push(idx);
                last_idx = idx;
            }
        }
    }

    let v_ts = i64::from(video.cfg.timescale);
    let mut max_depth = 0usize;
    let mut max_shift = 0i64;

    let mut eval_points = |points: &[(i64, bool)]| {
        if points.len() < 2 {
            return;
        }
        let pts: Vec<i64> = points.iter().map(|&(p, _)| p).collect();
        let mut g_start = 0usize;
        let mut process_gop = |start: usize, end: usize| {
            if end - start < 2 {
                return;
            }
            let (gop_depth, gop_shift) = compute_mkv_gop_reorder(&pts[start..end]);
            if gop_depth > MAX_MKV_REORDER_DEPTH {
                return;
            }
            if gop_depth > max_depth {
                max_depth = gop_depth;
            }
            if gop_shift > max_shift {
                max_shift = gop_shift;
            }
        };
        for i in 1..points.len() {
            if points[i].1 {
                process_gop(g_start, i);
                g_start = i;
            }
        }
        process_gop(g_start, points.len());
    };

    for c_idx in sample_indices {
        let cluster_off = cues[c_idx].cluster_offset as u64;
        if cluster_off >= seg_end_offset {
            continue;
        }
        let mut limit = seg_end_offset;
        if c_idx + 1 < cues.len() {
            let next_off = cues[c_idx + 1].cluster_offset as u64;
            if next_off > cluster_off && next_off < limit {
                limit = next_off;
            }
        }
        let mut points: Vec<(i64, bool)> = Vec::new();
        walk_mkv_cluster_span_headers(
            r,
            cluster_off,
            limit,
            seg_end_offset,
            Some(video.track_number),
            |blk, c_ts, b_dur| {
                if blk.track_number != video.track_number {
                    return false;
                }
                let mut frame_dur_ns = video.default_dur_ns as i64;
                if b_dur > 0 && blk.frame_count > 0 {
                    frame_dur_ns =
                        (b_dur.saturating_mul(timestamp_scale) / blk.frame_count as u64) as i64;
                }
                let base_ns = (c_ts + i64::from(blk.relative_ts)) * (timestamp_scale as i64);
                for i in 0..blk.frame_count {
                    if points.len() >= MAX_FRAMES_PER_SAMPLE_CUE {
                        return true;
                    }
                    let pts_ts = rescale_i64(
                        base_ns + (i as i64) * frame_dur_ns,
                        v_ts,
                        1_000_000_000,
                    )
                    .max(0);
                    points.push((pts_ts, blk.keyframe && i == 0));
                }
                points.len() >= MAX_FRAMES_PER_SAMPLE_CUE
            },
        );
        eval_points(&points);
    }

    (max_depth, max_shift)
}

fn walk_mkv_cluster_span_headers<F>(
    r: &dyn IndexReader,
    start_off: u64,
    end_off: u64,
    seg_end_offset: u64,
    target_track: Option<u64>,
    mut on_block: F,
) where
    F: FnMut(&MkvBlockHeader, i64, u64) -> bool,
{
    let end_off = end_off
        .min(seg_end_offset)
        .min(start_off.saturating_add(MAX_MKV_CLUSTER_BYTES as u64));
    if start_off >= end_off {
        return;
    }

    let mut win = HeaderSkipWindow::new(r, end_off);
    let mut pos = start_off;
    while pos < end_off {
        let Some((id, sz, hl, unk)) = win.read_ebml_header(pos) else {
            break;
        };
        if id != MKV_ID_CLUSTER {
            if is_mkv_top_level_id(id) || unk {
                break;
            }
            let Some(next) = pos.checked_add(hl as u64).and_then(|p| p.checked_add(sz)) else {
                break;
            };
            pos = next;
            continue;
        }
        let payload_start = pos.saturating_add(hl as u64);
        let payload_end = if unk {
            end_off
        } else {
            payload_start.saturating_add(sz).min(end_off)
        };
        if walk_mkv_cluster_payload_headers(
            &mut win,
            payload_start,
            payload_end,
            target_track,
            &mut on_block,
        ) {
            return;
        }
        if unk {
            break;
        }
        pos = payload_end;
    }
}

fn walk_mkv_cluster_payload_headers<F>(
    win: &mut HeaderSkipWindow<'_>,
    payload_start: u64,
    payload_end: u64,
    target_track: Option<u64>,
    on_block: &mut F,
) -> bool
where
    F: FnMut(&MkvBlockHeader, i64, u64) -> bool,
{
    const MAX_ELEMENTS_PER_SAMPLE_CUE: usize = 4096;

    let mut cluster_ts = 0i64;
    let mut pos = payload_start;
    let mut elements = 0usize;
    while pos < payload_end && elements < MAX_ELEMENTS_PER_SAMPLE_CUE {
        elements += 1;
        let Some((cid, csz, chl, cunk)) = win.read_ebml_header(pos) else {
            break;
        };
        if is_mkv_top_level_id(cid) || cunk {
            break;
        }
        let p_start = pos.saturating_add(chl as u64);
        let Some(p_end) = p_start.checked_add(csz) else {
            break;
        };
        if p_end > payload_end {
            break;
        }
        match cid {
            MKV_ID_CLUSTER_TIMESTAMP => {
                if csz > 0 && csz <= 8 {
                    if let Some(ts_bytes) = win.peek(p_start, csz as usize) {
                        if let Some(v) = ebml_uint(ts_bytes) {
                            cluster_ts = v as i64;
                        }
                    }
                }
            }
            MKV_ID_SIMPLE_BLOCK => {
                if csz <= MAX_MKV_BLOCK_BYTES as u64 {
                    if let Some(blk) = decode_mkv_block_header_only(win, p_start, csz, true) {
                        if target_track.is_none_or(|t| blk.track_number == t)
                            && on_block(&blk, cluster_ts, 0)
                        {
                            return true;
                        }
                    }
                }
            }
            MKV_ID_BLOCK_GROUP => {
                if csz <= MAX_MKV_BLOCK_BYTES as u64 {
                    let mut block_hdr: Option<MkvBlockHeader> = None;
                    let mut block_dur = 0u64;
                    let mut has_reference = false;
                    let mut bg_pos = p_start;
                    while bg_pos < p_end {
                        let Some((bid, bsz, bhl, bunk)) = win.read_ebml_header(bg_pos) else {
                            break;
                        };
                        if bunk {
                            break;
                        }
                        let bp_start = bg_pos.saturating_add(bhl as u64);
                        let Some(bp_end) = bp_start.checked_add(bsz) else {
                            break;
                        };
                        if bp_end > p_end {
                            break;
                        }
                        match bid {
                            MKV_ID_BLOCK => {
                                if let Some(hdr) =
                                    decode_mkv_block_header_only(win, bp_start, bsz, false)
                                {
                                    if target_track.is_some_and(|t| hdr.track_number != t) {
                                        block_hdr = None;
                                        break;
                                    }
                                    block_hdr = Some(hdr);
                                }
                            }
                            MKV_ID_BLOCK_DURATION => {
                                if bsz > 0 && bsz <= 8 {
                                    if let Some(dur_bytes) = win.peek(bp_start, bsz as usize) {
                                        if let Some(v) = ebml_uint(dur_bytes) {
                                            block_dur = v;
                                        }
                                    }
                                }
                            }
                            MKV_ID_REFERENCE_BLOCK => {
                                has_reference = true;
                            }
                            _ => {}
                        }
                        bg_pos = bp_end;
                    }
                    if let Some(mut blk) = block_hdr {
                        // In Matroska BlockGroup (0xA0), absence of ReferenceBlock (0xFB)
                        // marks the block as a keyframe (matching Go decodeMKVBlockGroupPayload).
                        blk.keyframe = !has_reference;
                        if on_block(&blk, cluster_ts, block_dur) {
                            return true;
                        }
                    }
                }
            }
            _ => {}
        }
        pos = p_end;
    }
    false
}

fn is_mkv_top_level_id(id: u32) -> bool {
    matches!(
        id,
        MKV_ID_CLUSTER
            | MKV_ID_CUES
            | MKV_ID_SEEK_HEAD
            | MKV_ID_INFO
            | MKV_ID_TRACKS
            | MKV_ID_CHAPTERS
            | MKV_ID_ATTACHMENTS
            | MKV_ID_TAGS
    )
}

fn mkv_time_to_ms(mkv_time: i64, timestamp_scale: u64) -> i64 {
    rescale_i64(mkv_time, timestamp_scale as i64, 1_000_000)
}

fn mkv_time_to_timescale(mkv_time: i64, timestamp_scale: u64, timescale: i64) -> i64 {
    rescale_i64(
        mkv_time.saturating_mul(timestamp_scale as i64),
        timescale,
        1_000_000_000,
    )
}

// --- EBML primitives ---

fn read_ebml_id(data: &[u8], pos: usize) -> Option<(u32, usize)> {
    if pos >= data.len() {
        return None;
    }
    let first = data[pos];
    if first == 0 {
        return None;
    }
    let length = first.leading_zeros() as usize + 1;
    if length > 4 || pos + length > data.len() {
        return None;
    }
    let mut id = 0u32;
    for i in 0..length {
        id = (id << 8) | u32::from(data[pos + i]);
    }
    Some((id, length))
}

fn read_ebml_size(data: &[u8], pos: usize) -> Option<(u64, usize, bool)> {
    if pos >= data.len() {
        return None;
    }
    let first = data[pos];
    if first == 0 {
        return None;
    }
    let length = first.leading_zeros() as usize + 1;
    if length > 8 || pos + length > data.len() {
        return None;
    }
    let mask = 0x80u8 >> (length - 1);
    let mut val = u64::from(first & (mask - 1));
    for i in 1..length {
        val = (val << 8) | u64::from(data[pos + i]);
    }
    let all_ones = (1u64 << (7 * length)) - 1;
    let unknown = val == all_ones;
    Some((val, length, unknown))
}

fn read_ebml_signed_vint(data: &[u8], pos: usize) -> Option<(i64, usize)> {
    let (_, n, _) = read_ebml_size(data, pos)?;
    if n == 0 || n > 8 {
        return None;
    }
    let first = data[pos];
    let mask = 0x80u8 >> (n - 1);
    let mut raw = u64::from(first & (mask - 1));
    for i in 1..n {
        raw = (raw << 8) | u64::from(data[pos + i]);
    }
    let bias = (1u64 << (7 * n - 1)) - 1;
    Some((raw as i64 - bias as i64, n))
}

fn read_ebml_header(data: &[u8], pos: usize) -> Option<(u32, u64, usize, bool)> {
    let (id, id_len) = read_ebml_id(data, pos)?;
    let (size, sz_len, unknown) = read_ebml_size(data, pos + id_len)?;
    Some((id, size, id_len + sz_len, unknown))
}

fn read_ebml_header_at(
    r: &dyn IndexReader,
    limit: u64,
    window: &[u8],
    offset: u64,
) -> Option<(u32, u64, usize, bool)> {
    if offset >= limit {
        return None;
    }
    if (offset as usize) < window.len() {
        if let Some(res) = read_ebml_header(window, offset as usize) {
            return Some(res);
        }
    }
    let need = ((limit - offset) as usize).min(12);
    let mut tmp = [0u8; 12];
    r.read_exact_at(&mut tmp[..need], offset).ok()?;
    read_ebml_header(&tmp[..need], 0)
}

fn read_window_or_reader(
    r: &dyn IndexReader,
    window: &[u8],
    offset: u64,
    size: usize,
    max_cap: usize,
) -> Option<Vec<u8>> {
    if size > max_cap {
        return None;
    }
    if let Some(end) = (offset as usize).checked_add(size) {
        if end <= window.len() {
            return Some(window[offset as usize..end].to_vec());
        }
    }
    let mut buf = vec![0u8; size];
    r.read_exact_at(&mut buf, offset).ok()?;
    Some(buf)
}

fn read_ebml_element_payload_at(
    r: &dyn IndexReader,
    limit: u64,
    offset: u64,
    expected_id: u32,
    max_cap: usize,
) -> Result<Vec<u8>, IndexError> {
    if offset >= limit {
        return Err(IndexError::unsupported("mkv_seek_out_of_range"));
    }
    let need = ((limit - offset) as usize).min(12);
    let mut tmp = [0u8; 12];
    r.read_exact_at(&mut tmp[..need], offset)
        .map_err(|_| IndexError::unsupported("mkv_read_element_failed"))?;
    let Some((id, sz, hl, unk)) = read_ebml_header(&tmp[..need], 0) else {
        return Err(IndexError::unsupported("mkv_invalid_element_header"));
    };
    if id != expected_id || unk {
        return Err(IndexError::unsupported("mkv_unexpected_element_id"));
    }
    if sz > max_cap as u64 {
        return Err(IndexError::unsupported("mkv_element_too_large"));
    }
    let payload_off = offset + hl as u64;
    if payload_off.checked_add(sz).is_none_or(|e| e > limit) {
        return Err(IndexError::unsupported("mkv_element_truncated"));
    }
    let mut buf = vec![0u8; sz as usize];
    r.read_exact_at(&mut buf, payload_off)
        .map_err(|_| IndexError::unsupported("mkv_read_element_failed"))?;
    Ok(buf)
}

fn walk_ebml<'a, F>(data: &'a [u8], mut f: F) -> bool
where
    F: FnMut(u32, &'a [u8]) -> bool,
{
    let mut pos = 0usize;
    while pos < data.len() {
        let Some((id, sz, hl, unk)) = read_ebml_header(data, pos) else {
            return false;
        };
        if unk {
            return false;
        }
        let start = pos + hl;
        let Some(end) = start.checked_add(sz as usize) else {
            return false;
        };
        if end > data.len() {
            return false;
        }
        if !f(id, &data[start..end]) {
            return true;
        }
        pos = end;
    }
    true
}

fn ebml_uint(data: &[u8]) -> Option<u64> {
    if data.is_empty() || data.len() > 8 {
        return None;
    }
    let mut v = 0u64;
    for &b in data {
        v = (v << 8) | u64::from(b);
    }
    Some(v)
}

fn ebml_float(data: &[u8]) -> Option<f64> {
    match data.len() {
        4 => Some(f64::from(f32::from_be_bytes([
            data[0], data[1], data[2], data[3],
        ]))),
        8 => Some(f64::from_be_bytes([
            data[0], data[1], data[2], data[3], data[4], data[5], data[6], data[7],
        ])),
        _ => None,
    }
}

fn append_ebml_id(dst: &mut Vec<u8>, id: u32) {
    if id <= 0xFF {
        dst.push(id as u8);
    } else if id <= 0xFFFF {
        dst.push((id >> 8) as u8);
        dst.push(id as u8);
    } else if id <= 0xFF_FFFF {
        dst.push((id >> 16) as u8);
        dst.push((id >> 8) as u8);
        dst.push(id as u8);
    } else {
        dst.extend_from_slice(&id.to_be_bytes());
    }
}

fn append_ebml_size(dst: &mut Vec<u8>, size: u64) {
    for n in 1..=8usize {
        let limit = (1u64 << (7 * n)) - 2;
        if size <= limit {
            let marker = 1u64 << (7 * n);
            let encoded = marker | size;
            for i in (0..n).rev() {
                dst.push((encoded >> (i * 8)) as u8);
            }
            return;
        }
    }
}

fn append_ebml_element(dst: &mut Vec<u8>, id: u32, payload: &[u8]) {
    append_ebml_id(dst, id);
    append_ebml_size(dst, payload.len() as u64);
    dst.extend_from_slice(payload);
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io;
    use std::sync::atomic::{AtomicU64, Ordering};

    struct CountingReader<'a> {
        data: &'a [u8],
        bytes_read: AtomicU64,
        read_calls: AtomicU64,
    }

    impl<'a> CountingReader<'a> {
        fn new(data: &'a [u8]) -> Self {
            Self {
                data,
                bytes_read: AtomicU64::new(0),
                read_calls: AtomicU64::new(0),
            }
        }

        fn bytes_read(&self) -> u64 {
            self.bytes_read.load(Ordering::Relaxed)
        }

        fn read_calls(&self) -> u64 {
            self.read_calls.load(Ordering::Relaxed)
        }
    }

    impl IndexReader for CountingReader<'_> {
        fn size(&self) -> u64 {
            self.data.len() as u64
        }

        fn read_exact_at(&self, buf: &mut [u8], offset: u64) -> io::Result<()> {
            let start = offset as usize;
            let end = start
                .checked_add(buf.len())
                .ok_or_else(|| io::Error::new(io::ErrorKind::UnexpectedEof, "offset overflow"))?;
            if end > self.data.len() {
                return Err(io::Error::new(io::ErrorKind::UnexpectedEof, "unexpected eof"));
            }
            buf.copy_from_slice(&self.data[start..end]);
            self.bytes_read
                .fetch_add(buf.len() as u64, Ordering::Relaxed);
            self.read_calls.fetch_add(1, Ordering::Relaxed);
            Ok(())
        }
    }

    fn ebml_uint_elem(id: u32, val: u64) -> Vec<u8> {
        let mut out = Vec::new();
        if val == 0 {
            append_ebml_element(&mut out, id, &[0]);
        } else {
            let bytes = val.to_be_bytes();
            let first = bytes.iter().position(|&b| b != 0).unwrap_or(7);
            append_ebml_element(&mut out, id, &bytes[first..]);
        }
        out
    }

    fn build_simple_block_elem(track: u8, rel_ts: i16, keyframe: bool, payload_len: usize) -> Vec<u8> {
        let mut payload = vec![0u8; 4 + payload_len];
        payload[0] = 0x80 | track;
        payload[1..3].copy_from_slice(&rel_ts.to_be_bytes());
        payload[3] = if keyframe { 0x80 } else { 0x00 };
        let mut out = Vec::new();
        append_ebml_element(&mut out, MKV_ID_SIMPLE_BLOCK, &payload);
        out
    }

    fn build_block_group_elem(
        track: u8,
        rel_ts: i16,
        payload_len: usize,
        ref_block: Option<i8>,
        ref_before_block: bool,
        block_dur: Option<u64>,
    ) -> Vec<u8> {
        let mut blk = vec![0u8; 4 + payload_len];
        blk[0] = 0x80 | track;
        blk[1..3].copy_from_slice(&rel_ts.to_be_bytes());
        blk[3] = 0x00;

        let mut bg_payload = Vec::new();
        if let Some(d) = block_dur {
            bg_payload.extend_from_slice(&ebml_uint_elem(MKV_ID_BLOCK_DURATION, d));
        }
        if ref_before_block {
            if let Some(rb) = ref_block {
                append_ebml_element(&mut bg_payload, MKV_ID_REFERENCE_BLOCK, &rb.to_be_bytes());
            }
        }
        append_ebml_element(&mut bg_payload, MKV_ID_BLOCK, &blk);
        if !ref_before_block {
            if let Some(rb) = ref_block {
                append_ebml_element(&mut bg_payload, MKV_ID_REFERENCE_BLOCK, &rb.to_be_bytes());
            }
        }

        let mut out = Vec::new();
        append_ebml_element(&mut out, MKV_ID_BLOCK_GROUP, &bg_payload);
        out
    }

    fn build_valid_hvcc() -> Vec<u8> {
        let mut hvcc = vec![0u8; 23];
        hvcc[0] = 1;
        hvcc[1] = 1;
        hvcc[12] = 150;
        hvcc[21] = 0xFF;
        hvcc
    }

    fn build_valid_av1c() -> Vec<u8> {
        vec![0x81, 0x08, 0x0C, 0x00]
    }

    fn build_dovi_block_add_mapping(id_type: u64, dv_bytes: &[u8]) -> Vec<u8> {
        let mut payload = Vec::new();
        payload.extend_from_slice(&ebml_uint_elem(MKV_ID_BLOCK_ADD_ID_TYPE, id_type));
        append_ebml_element(&mut payload, MKV_ID_BLOCK_ADD_ID_EXTRA_DATA, dv_bytes);
        let mut out = Vec::new();
        append_ebml_element(&mut out, MKV_ID_BLOCK_ADD_MAPPING, &payload);
        out
    }

    fn build_test_mkv_with_clusters(
        video_codec_id: &str,
        codec_private: &[u8],
        dv_mapping: Option<(u64, &[u8])>,
        clusters: &[(u64, Vec<u8>)],
    ) -> Vec<u8> {
        let mut ebml_payload = Vec::new();
        append_ebml_element(&mut ebml_payload, MKV_ID_DOC_TYPE, b"matroska");
        let mut ebml_hdr = Vec::new();
        append_ebml_element(&mut ebml_hdr, MKV_ID_HEADER, &ebml_payload);

        let mut info_payload = Vec::new();
        info_payload.extend_from_slice(&ebml_uint_elem(MKV_ID_TIMESTAMP_SCALE, 1_000_000));
        let mut info_elem = Vec::new();
        append_ebml_element(&mut info_elem, MKV_ID_INFO, &info_payload);

        let mut video_dims = Vec::new();
        video_dims.extend_from_slice(&ebml_uint_elem(MKV_ID_PIXEL_WIDTH, 3840));
        video_dims.extend_from_slice(&ebml_uint_elem(MKV_ID_PIXEL_HEIGHT, 2160));
        let mut track_entry_payload = Vec::new();
        track_entry_payload.extend_from_slice(&ebml_uint_elem(MKV_ID_TRACK_NUMBER, 1));
        track_entry_payload.extend_from_slice(&ebml_uint_elem(MKV_ID_TRACK_TYPE, 1));
        track_entry_payload.extend_from_slice(&ebml_uint_elem(MKV_ID_DEFAULT_DURATION, 40_000_000));
        append_ebml_element(&mut track_entry_payload, MKV_ID_CODEC_ID, video_codec_id.as_bytes());
        append_ebml_element(&mut track_entry_payload, MKV_ID_CODEC_PRIVATE, codec_private);
        append_ebml_element(&mut track_entry_payload, MKV_ID_VIDEO, &video_dims);
        if let Some((dv_type, dv_bytes)) = dv_mapping {
            track_entry_payload.extend_from_slice(&build_dovi_block_add_mapping(dv_type, dv_bytes));
        }
        let mut tracks_payload = Vec::new();
        append_ebml_element(&mut tracks_payload, MKV_ID_TRACK_ENTRY, &track_entry_payload);
        let mut tracks_elem = Vec::new();
        append_ebml_element(&mut tracks_elem, MKV_ID_TRACKS, &tracks_payload);

        let mut seg_body = Vec::new();
        seg_body.extend_from_slice(&info_elem);
        seg_body.extend_from_slice(&tracks_elem);

        let mut cues_payload = Vec::new();
        for (cue_time, cluster_payload) in clusters {
            let cluster_rel_pos = seg_body.len() as u64;
            append_ebml_element(&mut seg_body, MKV_ID_CLUSTER, cluster_payload);

            let mut ctp = Vec::new();
            ctp.extend_from_slice(&ebml_uint_elem(MKV_ID_CUE_TRACK, 1));
            ctp.extend_from_slice(&ebml_uint_elem(MKV_ID_CUE_CLUSTER_POSITION, cluster_rel_pos));
            let mut cp = Vec::new();
            cp.extend_from_slice(&ebml_uint_elem(MKV_ID_CUE_TIME, *cue_time));
            append_ebml_element(&mut cp, MKV_ID_CUE_TRACK_POSITIONS, &ctp);
            append_ebml_element(&mut cues_payload, MKV_ID_CUE_POINT, &cp);
        }
        append_ebml_element(&mut seg_body, MKV_ID_CUES, &cues_payload);

        let mut file = ebml_hdr;
        append_ebml_element(&mut file, MKV_ID_SEGMENT, &seg_body);
        file
    }

    #[test]
    fn test_reorder_probe_skips_payload_bytes() {
        // Build 20 Cues, each containing 8 large 32 KiB video frames (with B-frame
        // reorder depth 2: PTS 0, 120, 40, 80, 240, 160, 200, 280 ms) plus interleaved
        // 2 KiB audio blocks -> > 5.4 MiB of total cluster payload bytes.
        let mut clusters = Vec::new();
        let frame_pattern: [(i16, bool); 8] = [
            (0, true),
            (120, false),
            (40, false),
            (80, false),
            (240, false),
            (160, false),
            (200, false),
            (280, false),
        ];
        for c in 0..20u64 {
            let cluster_ts = c * 1000;
            let mut cp = Vec::new();
            cp.extend_from_slice(&ebml_uint_elem(MKV_ID_CLUSTER_TIMESTAMP, cluster_ts));
            for &(rel_ts, is_key) in &frame_pattern {
                cp.extend_from_slice(&build_simple_block_elem(1, rel_ts, is_key, 32 * 1024));
                cp.extend_from_slice(&build_simple_block_elem(2, rel_ts, true, 2 * 1024));
            }
            clusters.push((cluster_ts, cp));
        }

        let mkv = build_test_mkv_with_clusters("V_MPEGH/ISO/HEVC", &build_valid_hvcc(), None, &clusters);
        let total_size = mkv.len() as u64;
        assert!(total_size > 5 * 1024 * 1024, "expected >5 MiB synthetic MKV");

        let meta = read_mkv_container_meta(&CountingReader::new(&mkv), total_size).unwrap();
        let (video_track, _, _, _) =
            parse_mkv_tracks_box_multi(&meta.tracks_payload, meta.timestamp_scale, 0, &[]).unwrap();
        let cues = parse_mkv_cues_box(
            &meta.cues_payload,
            meta.seg_data_offset,
            meta.seg_end_offset,
            meta.timestamp_scale,
            1,
        )
        .unwrap();

        let probe_reader = CountingReader::new(&mkv);
        let (depth, shift) = compute_mkv_global_video_reorder(
            &probe_reader,
            meta.seg_end_offset,
            meta.timestamp_scale,
            video_track.as_ref(),
            &cues,
        );

        assert_eq!(depth, 2, "expected exact B-frame reorder depth 2");
        // Timescale is 1000 (1_000_000_000 / 1_000_000); rawDTS [0,40,80,120] vs
        // PTS [0,120,40,80] yields max(rawDTS[i] - PTS[i]) = 80 - 40 = 40 ticks.
        assert_eq!(shift, 40, "expected exact reorder shift 40 ticks");

        assert!(probe_reader.read_calls() > 0);
        // Header-only payload skipping must read far less than the >5.4 MiB cluster data
        // (16 sampled cues * 16 blocks * <=64 B ≈ ~16 KiB).
        assert!(
            probe_reader.bytes_read() < 64 * 1024,
            "reorder probe read {} bytes (expected < 64 KiB for >5 MiB clusters)",
            probe_reader.bytes_read()
        );
    }

    #[test]
    fn test_block_group_reference_block_keyframe_detection() {
        // Build a cluster using BlockGroup (0xA0) with two GOPs:
        // - GOP 1: keyframe (no ReferenceBlock) at 0ms, then B-reordered frames at 120ms, 40ms, 80ms
        //   (testing ReferenceBlock both BEFORE and AFTER the Block payload).
        // - GOP 2: keyframe (no ReferenceBlock) at 160ms, then a P-frame at 200ms with ReferenceBlock.
        // Also interleave an audio BlockGroup (track 2) with a large payload.
        let mut cp = Vec::new();
        cp.extend_from_slice(&ebml_uint_elem(MKV_ID_CLUSTER_TIMESTAMP, 1000));
        cp.extend_from_slice(&build_block_group_elem(1, 0, 8 * 1024, None, false, Some(40)));
        cp.extend_from_slice(&build_block_group_elem(2, 0, 4 * 1024, None, false, Some(20)));
        cp.extend_from_slice(&build_block_group_elem(1, 120, 8 * 1024, Some(-40), false, Some(40)));
        cp.extend_from_slice(&build_block_group_elem(1, 40, 8 * 1024, Some(-40), true, Some(40)));
        cp.extend_from_slice(&build_block_group_elem(1, 80, 8 * 1024, Some(-40), false, Some(40)));
        cp.extend_from_slice(&build_block_group_elem(1, 160, 8 * 1024, None, false, Some(40)));
        cp.extend_from_slice(&build_block_group_elem(1, 200, 8 * 1024, Some(-40), false, Some(40)));

        let mut cluster_bytes = Vec::new();
        append_ebml_element(&mut cluster_bytes, MKV_ID_CLUSTER, &cp);

        let reader = CountingReader::new(&cluster_bytes);
        let mut seen: Vec<(i16, bool, u64)> = Vec::new();
        walk_mkv_cluster_span_headers(
            &reader,
            0,
            cluster_bytes.len() as u64,
            cluster_bytes.len() as u64,
            Some(1),
            |blk, _c_ts, b_dur| {
                seen.push((blk.relative_ts, blk.keyframe, b_dur));
                false
            },
        );

        assert_eq!(
            seen,
            vec![
                (0, true, 40),
                (120, false, 40),
                (40, false, 40),
                (80, false, 40),
                (160, true, 40),
                (200, false, 40),
            ],
            "BlockGroup without ReferenceBlock must be keyframe=true; with ReferenceBlock must be keyframe=false"
        );
        // Verify payload bytes (~52 KiB) were skipped.
        assert!(
            reader.bytes_read() < 2048,
            "BlockGroup walker read {} bytes (expected < 2 KiB)",
            reader.bytes_read()
        );

        // Also verify full reorder computation on BlockGroup-only MKV.
        let mkv = build_test_mkv_with_clusters(
            "V_MPEGH/ISO/HEVC",
            &build_valid_hvcc(),
            None,
            &[(1000, cp)],
        );
        let idx = index_multi_audio_mkv(&CountingReader::new(&mkv), 0, &[]).unwrap();
        assert_eq!(idx.global_max_reorder_depth, 2);
        assert_eq!(idx.video_reorder_shift, 40);
    }

    #[test]
    fn test_mkv_dovi_sample_entry_type() {
        let dv_payload: [u8; 24] = [
            0x01, 0x00, 0x10, 0x36, // profile 8, level 6
            0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
            0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
        ];
        let mut cp = Vec::new();
        cp.extend_from_slice(&ebml_uint_elem(MKV_ID_CLUSTER_TIMESTAMP, 0));
        cp.extend_from_slice(&build_simple_block_elem(1, 0, true, 64));

        // 1. HEVC + dvcC -> sample_entry_type == "dvh1"
        let mkv_hevc_dvcc = build_test_mkv_with_clusters(
            "V_MPEGH/ISO/HEVC",
            &build_valid_hvcc(),
            Some((0x6476_6343, &dv_payload)),
            &[(0, cp.clone())],
        );
        let idx_dvcc = index_multi_audio_mkv(&CountingReader::new(&mkv_hevc_dvcc), 0, &[]).unwrap();
        let v_dvcc = idx_dvcc.video_track.as_ref().unwrap();
        assert_eq!(v_dvcc.sample_entry_type, "dvh1");
        assert_eq!(v_dvcc.dv_config_box_type, "dvcC");
        assert_eq!(v_dvcc.dv_config, dv_payload);

        // 2. HEVC + dvvC -> sample_entry_type == "dvh1"
        let mkv_hevc_dvvc = build_test_mkv_with_clusters(
            "V_MPEGH/ISO/HEVC",
            &build_valid_hvcc(),
            Some((0x6476_7643, &dv_payload)),
            &[(0, cp.clone())],
        );
        let idx_dvvc = index_multi_audio_mkv(&CountingReader::new(&mkv_hevc_dvvc), 0, &[]).unwrap();
        let v_dvvc = idx_dvvc.video_track.as_ref().unwrap();
        assert_eq!(v_dvvc.sample_entry_type, "dvh1");
        assert_eq!(v_dvvc.dv_config_box_type, "dvvC");

        // 3. HEVC without DoVi -> sample_entry_type == ""
        let mkv_hevc_sdr = build_test_mkv_with_clusters(
            "V_MPEGH/ISO/HEVC",
            &build_valid_hvcc(),
            None,
            &[(0, cp.clone())],
        );
        let idx_sdr = index_multi_audio_mkv(&CountingReader::new(&mkv_hevc_sdr), 0, &[]).unwrap();
        assert_eq!(idx_sdr.video_track.as_ref().unwrap().sample_entry_type, "");

        // 4. AV1 + dvvC -> sample_entry_type == "dav1"
        let mkv_av1_dv = build_test_mkv_with_clusters(
            "V_AV1",
            &build_valid_av1c(),
            Some((0x6476_7643, &dv_payload)),
            &[(0, cp.clone())],
        );
        let idx_av1_dv = index_multi_audio_mkv(&CountingReader::new(&mkv_av1_dv), 0, &[]).unwrap();
        let v_av1_dv = idx_av1_dv.video_track.as_ref().unwrap();
        assert_eq!(v_av1_dv.sample_entry_type, "dav1");
        assert_eq!(v_av1_dv.dv_config_box_type, "dvvC");

        // 5. AV1 without DoVi -> sample_entry_type == ""
        let mkv_av1_sdr = build_test_mkv_with_clusters(
            "V_AV1",
            &build_valid_av1c(),
            None,
            &[(0, cp)],
        );
        let idx_av1_sdr =
            index_multi_audio_mkv(&CountingReader::new(&mkv_av1_sdr), 0, &[]).unwrap();
        assert_eq!(
            idx_av1_sdr.video_track.as_ref().unwrap().sample_entry_type,
            ""
        );
    }
}
