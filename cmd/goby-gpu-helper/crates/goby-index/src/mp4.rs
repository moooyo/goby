use std::collections::HashMap;

use super::types::{
    build_dfla_payload, normalize_iso639_lang, opus_head_to_dops, parse_flac_metadata, rescale_i64,
    Codec, ColorInfo, ContainerTables, IndexError, Keyframe, Mp4CtsCheckpoint, Mp4CttsEntry,
    Mp4MultiAudioIndex, Mp4StscEntry, Mp4SttsEntry, Mp4TimeCheckpoint, Mp4TrackTable,
    MultiAudioIndex, MultiAudioTrack, TrackConfig, MAX_INDEX_MEMORY_BYTES, MAX_MP4_MOOV_BYTES,
    MILLISECONDS_PER_SECOND, MP4_TIME_CHECKPOINT_INTERVAL,
};
use super::IndexReader;

struct Mp4Box<'a> {
    typ: [u8; 4],
    payload: &'a [u8],
}

fn walk_mp4_boxes<'a, F>(data: &'a [u8], mut f: F) -> Result<(), IndexError>
where
    F: FnMut(Mp4Box<'a>) -> Result<(), IndexError>,
{
    let mut pos = 0usize;
    while pos + 8 <= data.len() {
        let mut size = u32::from_be_bytes([data[pos], data[pos + 1], data[pos + 2], data[pos + 3]]) as u64;
        let typ = [data[pos + 4], data[pos + 5], data[pos + 6], data[pos + 7]];
        let mut hdr_len = 8usize;
        if size == 1 {
            if pos + 16 > data.len() {
                return Err(IndexError::unsupported("mp4_truncated_box"));
            }
            size = u64::from_be_bytes([
                data[pos + 8],
                data[pos + 9],
                data[pos + 10],
                data[pos + 11],
                data[pos + 12],
                data[pos + 13],
                data[pos + 14],
                data[pos + 15],
            ]);
            hdr_len = 16;
        } else if size == 0 {
            size = (data.len() - pos) as u64;
        }
        if size < hdr_len as u64 || size > (data.len() - pos) as u64 {
            return Err(IndexError::unsupported("mp4_invalid_box_size"));
        }
        let end = pos + size as usize;
        f(Mp4Box {
            typ,
            payload: &data[pos + hdr_len..end],
        })?;
        pos = end;
    }
    Ok(())
}

pub fn index_multi_audio_mp4(
    r: &dyn IndexReader,
    video_track_idx: i32,
    audio_track_idxs: &[i32],
) -> Result<MultiAudioIndex, IndexError> {
    let size = r.size();
    let mut moov_offset: u64 = 0;
    let mut moov_size: usize = 0;
    let mut found_moov = false;
    let mut offset: u64 = 0;
    let mut hdr = [0u8; 16];

    while offset + 8 <= size {
        r.read_exact_at(&mut hdr[..8], offset)
            .map_err(|_| IndexError::unsupported("mp4_read_header_failed"))?;
        let mut box_size = u32::from_be_bytes([hdr[0], hdr[1], hdr[2], hdr[3]]) as u64;
        let box_type = [hdr[4], hdr[5], hdr[6], hdr[7]];
        let mut hdr_len = 8u64;
        if box_size == 1 {
            if offset + 16 > size {
                return Err(IndexError::unsupported("mp4_truncated_box"));
            }
            r.read_exact_at(&mut hdr[8..16], offset + 8)
                .map_err(|_| IndexError::unsupported("mp4_read_header_failed"))?;
            let u = u64::from_be_bytes([
                hdr[8], hdr[9], hdr[10], hdr[11], hdr[12], hdr[13], hdr[14], hdr[15],
            ]);
            if u < 16 || u > size - offset {
                return Err(IndexError::unsupported("mp4_invalid_box_size"));
            }
            box_size = u;
            hdr_len = 16;
        } else if box_size == 0 {
            box_size = size - offset;
        }
        if box_size < hdr_len || box_size > size - offset {
            return Err(IndexError::unsupported("mp4_invalid_box_size"));
        }

        match &box_type {
            b"moof" | b"mfra" => return Err(IndexError::unsupported("mp4_fragmented")),
            b"moov" => {
                if found_moov {
                    return Err(IndexError::unsupported("mp4_multiple_moov"));
                }
                let payload_size = box_size - hdr_len;
                if payload_size == 0 {
                    return Err(IndexError::unsupported("mp4_empty_moov"));
                }
                if payload_size > MAX_MP4_MOOV_BYTES as u64 {
                    return Err(IndexError::unsupported("mp4_moov_too_large"));
                }
                moov_offset = offset + hdr_len;
                moov_size = payload_size as usize;
                found_moov = true;
            }
            _ => {}
        }
        offset += box_size;
    }

    if !found_moov {
        return Err(IndexError::unsupported("mp4_no_moov"));
    }

    let mut moov = vec![0u8; moov_size];
    r.read_exact_at(&mut moov, moov_offset)
        .map_err(|_| IndexError::unsupported("mp4_read_moov_failed"))?;

    let mut audio_slot_by_idx: HashMap<i32, usize> = HashMap::with_capacity(audio_track_idxs.len());
    for (slot, &c_idx) in audio_track_idxs.iter().enumerate() {
        audio_slot_by_idx.insert(c_idx, slot);
    }

    let mut movie_timescale: u32 = 0;
    let mut movie_duration: u64 = 0;
    let mut has_mvhd = false;
    let mut trak_idx: i32 = 0;
    let mut video_table: Option<Mp4TrackTable> = None;
    let mut audio_tables: Vec<Option<Mp4TrackTable>> = vec![None; audio_track_idxs.len()];
    let mut mem_used: usize = 0;

    walk_mp4_boxes(&moov, |b| {
        match &b.typ {
            b"mvex" => return Err(IndexError::unsupported("mp4_fragmented")),
            b"mvhd" => {
                let (ts, dur) = parse_mvhd_box(b.payload)
                    .ok_or_else(|| IndexError::unsupported("mp4_invalid_mvhd"))?;
                movie_timescale = ts;
                movie_duration = dur;
                has_mvhd = true;
            }
            b"trak" => {
                let cur_idx = trak_idx;
                trak_idx += 1;
                let want_video = cur_idx == video_track_idx;
                let audio_slot = audio_slot_by_idx.get(&cur_idx).copied();
                if !want_video && audio_slot.is_none() {
                    return Ok(());
                }
                let expected_handler = if want_video { b"vide" } else { b"soun" };
                let (mut tbl, tbl_mem) =
                    parse_mp4_trak_table(b.payload, expected_handler, mem_used)?;
                mem_used = mem_used.saturating_add(tbl_mem);
                if mem_used > MAX_INDEX_MEMORY_BYTES {
                    return Err(IndexError::unsupported("mp4_index_too_large"));
                }
                tbl.cfg.track_id = 1;
                if want_video {
                    video_table = Some(tbl);
                } else if let Some(slot) = audio_slot {
                    tbl.cfg.language = normalize_iso639_lang(&tbl.cfg.language);
                    audio_tables[slot] = Some(tbl);
                }
            }
            _ => {}
        }
        Ok(())
    })?;

    if !has_mvhd || movie_timescale == 0 {
        return Err(IndexError::unsupported("mp4_missing_mvhd"));
    }
    if video_track_idx >= 0 && video_table.is_none() {
        return Err(IndexError::unsupported("video_track_not_found"));
    }

    let mut resolved_audios: Vec<Mp4TrackTable> = Vec::with_capacity(audio_tables.len());
    for slot in audio_tables {
        let mut tbl = slot.ok_or_else(|| IndexError::unsupported("audio_track_not_found"))?;
        resolve_elst(&mut tbl, movie_timescale)?;
        resolved_audios.push(tbl);
    }

    if let Some(ref mut vt) = video_table {
        resolve_elst(vt, movie_timescale)?;
    }

    let mut duration_ms: i64 = 0;
    if movie_duration > 0 {
        duration_ms = rescale_i64(
            movie_duration as i64,
            MILLISECONDS_PER_SECOND,
            i64::from(movie_timescale),
        );
    }
    if let Some(ref vt) = video_table {
        if vt.total_duration > 0 {
            let v_dur = rescale_i64(
                vt.total_duration + vt.edit_shift,
                MILLISECONDS_PER_SECOND,
                i64::from(vt.cfg.timescale),
            );
            if v_dur > duration_ms {
                duration_ms = v_dur;
            }
        }
    }
    if duration_ms <= 0 {
        for at in &resolved_audios {
            if at.total_duration > 0 {
                let a_dur = rescale_i64(
                    at.total_duration + at.edit_shift,
                    MILLISECONDS_PER_SECOND,
                    i64::from(at.cfg.timescale),
                );
                if a_dur > duration_ms {
                    duration_ms = a_dur;
                }
            }
        }
    }

    let mut keyframes: Vec<Keyframe> = Vec::new();
    if let Some(ref vt) = video_table {
        if vt.sample_count > 0 {
            let kf_count = if vt.has_stss {
                vt.stss.len()
            } else {
                vt.sample_count as usize
            };
            let kf_mem = kf_count.saturating_mul(40);
            if mem_used.saturating_add(kf_mem) > MAX_INDEX_MEMORY_BYTES {
                return Err(IndexError::unsupported("mp4_index_too_large"));
            }
            keyframes.reserve(kf_count);

            let mut append_kf = |sample_idx: usize| -> Result<(), IndexError> {
                let dts = vt.dts_at(sample_idx);
                let cts = i64::from(vt.cts_at(sample_idx));
                let pts = dts + cts + vt.edit_shift;
                let (off, _) = vt.sample_offset_and_size(sample_idx)?;
                keyframes.push(Keyframe {
                    sample_index: sample_idx as i32,
                    pts,
                    dts: dts + vt.dts_shift,
                    time_ms: rescale_i64(pts, MILLISECONDS_PER_SECOND, i64::from(vt.cfg.timescale)),
                    offset: off,
                });
                Ok(())
            };

            if vt.has_stss {
                for &sync_one_based in &vt.stss {
                    if sync_one_based == 0 || sync_one_based > vt.sample_count {
                        continue;
                    }
                    append_kf((sync_one_based - 1) as usize)?;
                }
            } else {
                for sample_idx in 0..vt.sample_count as usize {
                    append_kf(sample_idx)?;
                }
            }
        }
    }

    let mut origin_ms: i64 = 0;
    if let Some(first_kf) = keyframes.first() {
        if first_kf.time_ms > 0 {
            origin_ms = first_kf.time_ms;
        }
    } else if let Some(first_audio) = resolved_audios.first() {
        if first_audio.sample_count > 0 {
            let first_pts =
                first_audio.dts_at(0) + i64::from(first_audio.cts_at(0)) + first_audio.edit_shift;
            if first_pts > 0 {
                origin_ms = rescale_i64(
                    first_pts,
                    MILLISECONDS_PER_SECOND,
                    i64::from(first_audio.cfg.timescale),
                );
            }
        }
    }

    let audio_out: Vec<MultiAudioTrack> = resolved_audios
        .iter()
        .enumerate()
        .map(|(i, tbl)| MultiAudioTrack {
            container_track_index: audio_track_idxs[i],
            track_number: 0,
            codec_id: String::new(),
            title: String::new(),
            cmaf_muxable: true,
            config: tbl.cfg.clone(),
        })
        .collect();

    let video_cfg = video_table.as_ref().map(|vt| vt.cfg.clone());

    Ok(MultiAudioIndex {
        container: "mp4",
        duration_ms,
        origin_ms,
        video_track: video_cfg,
        video_track_idx,
        audio_tracks: audio_out,
        subtitle_tracks: Vec::new(),
        keyframes,
        global_max_reorder_depth: 0,
        video_reorder_shift: 0,
        tables: ContainerTables::Mp4(Mp4MultiAudioIndex {
            file_size: size as i64,
            movie_timescale,
            movie_duration,
            video: video_table,
            audios: resolved_audios,
        }),
    })
}

fn parse_mvhd_box(b: &[u8]) -> Option<(u32, u64)> {
    if b.len() < 20 {
        return None;
    }
    match b[0] {
        0 => {
            let ts = u32::from_be_bytes([b[12], b[13], b[14], b[15]]);
            let dur = u64::from(u32::from_be_bytes([b[16], b[17], b[18], b[19]]));
            if ts > 0 { Some((ts, dur)) } else { None }
        }
        1 => {
            if b.len() < 32 {
                return None;
            }
            let ts = u32::from_be_bytes([b[20], b[21], b[22], b[23]]);
            let dur = u64::from_be_bytes([
                b[24], b[25], b[26], b[27], b[28], b[29], b[30], b[31],
            ]);
            if ts > 0 { Some((ts, dur)) } else { None }
        }
        _ => None,
    }
}

fn parse_tkhd_matrix(b: &[u8]) -> Option<(u16, u16, bool)> {
    if b.len() < 84 {
        return None;
    }
    let base = match b[0] {
        0 => 32usize,
        1 => {
            if b.len() < 96 {
                return None;
            }
            44usize
        }
        _ => return None,
    };
    let m_off = base + 8;
    let a = i32::from_be_bytes([b[m_off], b[m_off + 1], b[m_off + 2], b[m_off + 3]]);
    let mb = i32::from_be_bytes([b[m_off + 4], b[m_off + 5], b[m_off + 6], b[m_off + 7]]);
    let mc = i32::from_be_bytes([b[m_off + 12], b[m_off + 13], b[m_off + 14], b[m_off + 15]]);
    let d = i32::from_be_bytes([b[m_off + 16], b[m_off + 17], b[m_off + 18], b[m_off + 19]]);
    let rotated = mb != 0 || mc != 0 || a <= 0 || d <= 0;
    let width = (u32::from_be_bytes([
        b[m_off + 36],
        b[m_off + 37],
        b[m_off + 38],
        b[m_off + 39],
    ]) >> 16) as u16;
    let height = (u32::from_be_bytes([
        b[m_off + 40],
        b[m_off + 41],
        b[m_off + 42],
        b[m_off + 43],
    ]) >> 16) as u16;
    Some((width, height, rotated))
}

fn parse_mdhd_box(b: &[u8]) -> Option<(u32, u64, String)> {
    if b.len() < 24 {
        return None;
    }
    let (ts, dur, lang_code) = match b[0] {
        0 => (
            u32::from_be_bytes([b[12], b[13], b[14], b[15]]),
            u64::from(u32::from_be_bytes([b[16], b[17], b[18], b[19]])),
            u16::from_be_bytes([b[20], b[21]]),
        ),
        1 => {
            if b.len() < 36 {
                return None;
            }
            (
                u32::from_be_bytes([b[20], b[21], b[22], b[23]]),
                u64::from_be_bytes([
                    b[24], b[25], b[26], b[27], b[28], b[29], b[30], b[31],
                ]),
                u16::from_be_bytes([b[32], b[33]]),
            )
        }
        _ => return None,
    };
    if ts == 0 {
        return None;
    }
    let c1 = (((lang_code >> 10) & 0x1F) + 0x60) as u8;
    let c2 = (((lang_code >> 5) & 0x1F) + 0x60) as u8;
    let c3 = ((lang_code & 0x1F) + 0x60) as u8;
    let lang = if c1.is_ascii_lowercase() && c2.is_ascii_lowercase() && c3.is_ascii_lowercase() {
        String::from_utf8(vec![c1, c2, c3]).unwrap_or_default()
    } else {
        String::new()
    };
    Some((ts, dur, lang))
}

fn parse_mp4_trak_table(
    trak: &[u8],
    expected_handler: &[u8; 4],
    mem_already: usize,
) -> Result<(Mp4TrackTable, usize), IndexError> {
    let mut has_tkhd = false;
    let mut tkhd_w = 0u16;
    let mut tkhd_h = 0u16;
    let mut rotated = false;
    let mut raw_elst: Option<&[u8]> = None;
    let mut mdhd_ts = 0u32;
    let mut mdhd_dur = 0u64;
    let mut lang = String::new();
    let mut handler_type = [0u8; 4];
    let mut stbl_payload: Option<&[u8]> = None;

    walk_mp4_boxes(trak, |b| {
        match &b.typ {
            b"tkhd" => {
                let (w, h, rot) = parse_tkhd_matrix(b.payload)
                    .ok_or_else(|| IndexError::unsupported("mp4_invalid_tkhd"))?;
                has_tkhd = true;
                tkhd_w = w;
                tkhd_h = h;
                rotated = rot;
            }
            b"edts" => {
                walk_mp4_boxes(b.payload, |eb| {
                    if &eb.typ == b"elst" {
                        if raw_elst.is_some() {
                            return Err(IndexError::unsupported("mp4_complex_elst"));
                        }
                        raw_elst = Some(eb.payload);
                    }
                    Ok(())
                })?;
            }
            b"mdia" => {
                walk_mp4_boxes(b.payload, |mb| {
                    match &mb.typ {
                        b"mdhd" => {
                            let (ts, dur, l) = parse_mdhd_box(mb.payload)
                                .ok_or_else(|| IndexError::unsupported("mp4_invalid_mdhd"))?;
                            mdhd_ts = ts;
                            mdhd_dur = dur;
                            lang = l;
                        }
                        b"hdlr" => {
                            if mb.payload.len() < 12 {
                                return Err(IndexError::unsupported("mp4_invalid_hdlr"));
                            }
                            handler_type.copy_from_slice(&mb.payload[8..12]);
                        }
                        b"minf" => {
                            walk_mp4_boxes(mb.payload, |minf_b| {
                                if &minf_b.typ == b"stbl" {
                                    stbl_payload = Some(minf_b.payload);
                                }
                                Ok(())
                            })?;
                        }
                        _ => {}
                    }
                    Ok(())
                })?;
            }
            _ => {}
        }
        Ok(())
    })?;

    let stbl = match stbl_payload {
        Some(s) if has_tkhd && !s.is_empty() && mdhd_ts != 0 => s,
        _ => return Err(IndexError::unsupported("mp4_incomplete_trak")),
    };
    if &handler_type != expected_handler {
        return if expected_handler == b"vide" {
            Err(IndexError::unsupported("video_track_not_found"))
        } else {
            Err(IndexError::unsupported("audio_track_not_found"))
        };
    }
    if expected_handler == b"vide" && rotated {
        return Err(IndexError::unsupported("mp4_rotated_video"));
    }

    let mut stsd_payload: &[u8] = &[];
    let mut stts_payload: &[u8] = &[];
    let mut ctts_payload: &[u8] = &[];
    let mut stss_payload: &[u8] = &[];
    let mut stsc_payload: &[u8] = &[];
    let mut stco_payload: &[u8] = &[];
    let mut co64_payload: &[u8] = &[];
    let mut stsz_payload: &[u8] = &[];

    walk_mp4_boxes(stbl, |b| {
        match &b.typ {
            b"stsd" => stsd_payload = b.payload,
            b"stts" => stts_payload = b.payload,
            b"ctts" => ctts_payload = b.payload,
            b"stss" => stss_payload = b.payload,
            b"stsc" => stsc_payload = b.payload,
            b"stco" => stco_payload = b.payload,
            b"co64" => co64_payload = b.payload,
            b"stsz" => stsz_payload = b.payload,
            b"stz2" => return Err(IndexError::unsupported("mp4_stz2_unsupported")),
            _ => {}
        }
        Ok(())
    })?;

    if stsd_payload.len() < 16
        || stts_payload.len() < 8
        || stsc_payload.len() < 8
        || stsz_payload.len() < 12
    {
        return Err(IndexError::unsupported("mp4_incomplete_stbl"));
    }
    if stco_payload.is_empty() && co64_payload.is_empty() {
        return Err(IndexError::unsupported("mp4_missing_chunk_offsets"));
    }

    let mut cfg = TrackConfig {
        timescale: mdhd_ts,
        duration: mdhd_dur,
        language: lang,
        ..TrackConfig::default()
    };
    parse_stsd_box(stsd_payload, expected_handler, &mut cfg)?;
    if expected_handler == b"vide" {
        if cfg.width == 0 {
            cfg.width = tkhd_w;
        }
        if cfg.height == 0 {
            cfg.height = tkhd_h;
        }
        if cfg.width == 0 || cfg.height == 0 {
            return Err(IndexError::unsupported("mp4_missing_video_dimensions"));
        }
    }

    let mut mem = 256
        + cfg.codec_config.len()
        + cfg.mastering_display.len()
        + cfg.content_light_level.len()
        + cfg.dv_config.len();

    let (const_size, sample_count, sample_sizes, stsz_mem) =
        parse_stsz_box(stsz_payload, mem_already + mem)?;
    mem += stsz_mem;

    let (stco32, co64, chunk_mem) = if !co64_payload.is_empty() {
        let (offs, m) = parse_co64_box(co64_payload, mem_already + mem)?;
        (Vec::new(), offs, m)
    } else {
        let (offs, m) = parse_stco_box(stco_payload, mem_already + mem)?;
        (offs, Vec::new(), m)
    };
    mem += chunk_mem;

    let (stsc, stsc_mem) = parse_stsc_box(stsc_payload, mem_already + mem)?;
    mem += stsc_mem;

    let (stts, stts_checkpts, total_duration, stts_mem) =
        parse_stts_box(stts_payload, mem_already + mem)?;
    mem += stts_mem;

    let (ctts, ctts_checkpts) = if !ctts_payload.is_empty() {
        let (c, ck, m) = parse_ctts_box(ctts_payload, mem_already + mem)?;
        mem += m;
        (c, ck)
    } else {
        (Vec::new(), Vec::new())
    };

    let (stss, has_stss) = if !stss_payload.is_empty() {
        let (s, m) = parse_stss_box(stss_payload, mem_already + mem)?;
        mem += m;
        (s, true)
    } else {
        (Vec::new(), false)
    };

    let tbl = Mp4TrackTable {
        cfg,
        sample_count,
        const_size,
        sample_sizes,
        stco32,
        co64,
        stsc,
        stss,
        has_stss,
        stts,
        stts_checkpts,
        ctts,
        ctts_checkpts,
        total_duration,
        edit_shift: 0,
        dts_shift: 0,
        cts_shift: 0,
        raw_elst: raw_elst.map(|s| s.to_vec()).unwrap_or_default(),
    };
    Ok((tbl, mem))
}

fn resolve_elst(t: &mut Mp4TrackTable, movie_timescale: u32) -> Result<(), IndexError> {
    if t.raw_elst.is_empty() {
        return Ok(());
    }
    let b = &t.raw_elst;
    if b.len() < 8 {
        return Err(IndexError::unsupported("mp4_invalid_elst"));
    }
    let version = b[0];
    let entry_count = u32::from_be_bytes([b[4], b[5], b[6], b[7]]);
    if entry_count == 0 {
        return Ok(());
    }
    if entry_count > 2 {
        return Err(IndexError::unsupported("mp4_complex_elst"));
    }

    struct ElstEntry {
        seg_dur: u64,
        media_time: i64,
        media_rate_int: i16,
        media_rate_frac: i16,
    }
    let mut entries = Vec::with_capacity(entry_count as usize);
    let mut pos = 8usize;
    for _ in 0..entry_count {
        match version {
            0 => {
                if pos + 12 > b.len() {
                    return Err(IndexError::unsupported("mp4_invalid_elst"));
                }
                entries.push(ElstEntry {
                    seg_dur: u64::from(u32::from_be_bytes([
                        b[pos],
                        b[pos + 1],
                        b[pos + 2],
                        b[pos + 3],
                    ])),
                    media_time: i64::from(i32::from_be_bytes([
                        b[pos + 4],
                        b[pos + 5],
                        b[pos + 6],
                        b[pos + 7],
                    ])),
                    media_rate_int: i16::from_be_bytes([b[pos + 8], b[pos + 9]]),
                    media_rate_frac: i16::from_be_bytes([b[pos + 10], b[pos + 11]]),
                });
                pos += 12;
            }
            1 => {
                if pos + 20 > b.len() {
                    return Err(IndexError::unsupported("mp4_invalid_elst"));
                }
                entries.push(ElstEntry {
                    seg_dur: u64::from_be_bytes([
                        b[pos],
                        b[pos + 1],
                        b[pos + 2],
                        b[pos + 3],
                        b[pos + 4],
                        b[pos + 5],
                        b[pos + 6],
                        b[pos + 7],
                    ]),
                    media_time: i64::from_be_bytes([
                        b[pos + 8],
                        b[pos + 9],
                        b[pos + 10],
                        b[pos + 11],
                        b[pos + 12],
                        b[pos + 13],
                        b[pos + 14],
                        b[pos + 15],
                    ]),
                    media_rate_int: i16::from_be_bytes([b[pos + 16], b[pos + 17]]),
                    media_rate_frac: i16::from_be_bytes([b[pos + 18], b[pos + 19]]),
                });
                pos += 20;
            }
            _ => return Err(IndexError::unsupported("mp4_invalid_elst")),
        }
    }

    let (empty_delay_media, media_start) = if entry_count == 1 {
        let e = &entries[0];
        if e.media_rate_int != 1 || e.media_rate_frac != 0 || e.media_time < 0 {
            return Err(IndexError::unsupported("mp4_complex_elst"));
        }
        (0i64, e.media_time)
    } else {
        let (e0, e1) = (&entries[0], &entries[1]);
        if e0.media_time != -1 || e0.seg_dur == 0 {
            return Err(IndexError::unsupported("mp4_complex_elst"));
        }
        if e1.media_time < 0 || e1.media_rate_int != 1 || e1.media_rate_frac != 0 {
            return Err(IndexError::unsupported("mp4_complex_elst"));
        }
        let delay = rescale_i64(
            e0.seg_dur as i64,
            i64::from(t.cfg.timescale),
            i64::from(movie_timescale),
        );
        (delay, e1.media_time)
    };

    t.edit_shift = empty_delay_media - media_start;
    if t.edit_shift >= 0 {
        t.dts_shift = t.edit_shift;
        t.cts_shift = 0;
    } else if !t.ctts.is_empty() {
        let mut min_ctts = t.ctts[0].offset;
        for e in &t.ctts[1..] {
            if e.offset < min_ctts {
                min_ctts = e.offset;
            }
        }
        // Keep every emitted CTSOffset = ctts + cts_shift >= 0 so CMAF segments
        // emit trun v0 (without edts/elst) and demuxers (including FFmpeg mov.c)
        // never apply a positive dts_shift that drifts video PTS ahead of audio.
        // Absorb up to min_ctts of a negative edit_shift into cts_shift, and put
        // the remaining negative shift into dts_shift (clamped monotonically at
        // t=0 during segment muxing).
        if min_ctts == i32::MIN {
            return Err(IndexError::unsupported("mp4_invalid_ctts"));
        }
        let min_shift = -i64::from(min_ctts);
        if t.edit_shift >= min_shift {
            t.dts_shift = 0;
            t.cts_shift = t.edit_shift as i32;
        } else {
            t.cts_shift = min_shift as i32;
            t.dts_shift = t.edit_shift - min_shift;
        }
    } else {
        t.dts_shift = t.edit_shift;
        t.cts_shift = 0;
    }
    Ok(())
}

fn parse_stsd_box(
    b: &[u8],
    handler_type: &[u8; 4],
    cfg: &mut TrackConfig,
) -> Result<(), IndexError> {
    if b.len() < 16 {
        return Err(IndexError::unsupported("mp4_invalid_stsd"));
    }
    let entry_count = u32::from_be_bytes([b[4], b[5], b[6], b[7]]);
    if entry_count != 1 {
        return Err(IndexError::unsupported("mp4_multi_stsd"));
    }
    let entry_size = u32::from_be_bytes([b[8], b[9], b[10], b[11]]) as usize;
    let fourcc = [b[12], b[13], b[14], b[15]];
    if entry_size < 8 || 8 + entry_size > b.len() {
        return Err(IndexError::unsupported("mp4_invalid_stsd"));
    }
    let entry = &b[16..8 + entry_size];

    if handler_type == b"vide" {
        if &fourcc == b"encv" {
            return Err(IndexError::unsupported("mp4_encrypted"));
        }
        if entry.len() < 78 {
            return Err(IndexError::unsupported("mp4_invalid_video_stsd"));
        }
        cfg.width = u16::from_be_bytes([entry[24], entry[25]]);
        cfg.height = u16::from_be_bytes([entry[26], entry[27]]);
        let children = &entry[78..];
        let mut found_cfg = false;
        walk_mp4_boxes(children, |child| {
            match &child.typ {
                b"sinf" => return Err(IndexError::unsupported("mp4_encrypted")),
                b"pasp" => {
                    if child.payload.len() >= 8 {
                        cfg.pixel_aspect = [
                            u32::from_be_bytes([
                                child.payload[0],
                                child.payload[1],
                                child.payload[2],
                                child.payload[3],
                            ]),
                            u32::from_be_bytes([
                                child.payload[4],
                                child.payload[5],
                                child.payload[6],
                                child.payload[7],
                            ]),
                        ];
                    }
                }
                b"colr" => {
                    if child.payload.len() >= 10 && &child.payload[0..4] == b"nclx" {
                        let full_range = child.payload.len() >= 11 && (child.payload[10] & 0x80) != 0;
                        cfg.color_info = Some(ColorInfo {
                            colour_primaries: u16::from_be_bytes([
                                child.payload[4],
                                child.payload[5],
                            ]),
                            transfer_characteristics: u16::from_be_bytes([
                                child.payload[6],
                                child.payload[7],
                            ]),
                            matrix_coefficients: u16::from_be_bytes([
                                child.payload[8],
                                child.payload[9],
                            ]),
                            full_range,
                        });
                    }
                }
                b"mdcv" => {
                    if child.payload.len() >= 24 {
                        cfg.mastering_display = child.payload[..24].to_vec();
                    }
                }
                b"clli" => {
                    if child.payload.len() >= 4 {
                        cfg.content_light_level = child.payload[..4].to_vec();
                    }
                }
                b"dvcC" | b"dvvC" | b"dvwC" => {
                    if child.payload.len() >= 4 {
                        cfg.dv_config_box_type =
                            String::from_utf8_lossy(&child.typ).into_owned();
                        cfg.dv_config = child.payload.to_vec();
                    }
                }
                b"avcC" => {
                    if &fourcc != b"avc1" && &fourcc != b"avc3" {
                        return Err(IndexError::unsupported("mp4_unsupported_video_codec"));
                    }
                    if child.payload.len() < 7 || child.payload[0] != 1 {
                        return Err(IndexError::unsupported("h264_invalid_avcc"));
                    }
                    cfg.codec = Codec::H264;
                    cfg.codec_config = child.payload.to_vec();
                    cfg.nal_length_size = usize::from(child.payload[4] & 0x03) + 1;
                    found_cfg = true;
                }
                b"hvcC" => {
                    if !matches!(&fourcc, b"hvc1" | b"hev1" | b"dvh1" | b"dvhe") {
                        return Err(IndexError::unsupported("mp4_unsupported_video_codec"));
                    }
                    if child.payload.len() < 23 || child.payload[0] != 1 {
                        return Err(IndexError::unsupported("hevc_invalid_hvcc"));
                    }
                    cfg.codec = Codec::Hevc;
                    cfg.codec_config = child.payload.to_vec();
                    cfg.nal_length_size = usize::from(child.payload[21] & 0x03) + 1;
                    if &fourcc == b"dvh1" || &fourcc == b"dvhe" {
                        cfg.sample_entry_type = "dvh1".to_string();
                    }
                    found_cfg = true;
                }
                b"av1C" => {
                    if &fourcc != b"av01" && &fourcc != b"dav1" {
                        return Err(IndexError::unsupported("mp4_unsupported_video_codec"));
                    }
                    if child.payload.len() < 4 || child.payload[0] != 0x81 {
                        return Err(IndexError::unsupported("av1_invalid_av1c"));
                    }
                    cfg.codec = Codec::Av1;
                    cfg.codec_config = child.payload.to_vec();
                    if &fourcc == b"dav1" {
                        cfg.sample_entry_type = "dav1".to_string();
                    }
                    found_cfg = true;
                }
                _ => {}
            }
            Ok(())
        })?;
        if !found_cfg {
            return Err(IndexError::unsupported("mp4_unsupported_video_codec"));
        }
        return Ok(());
    }

    if handler_type == b"soun" {
        if &fourcc == b"enca" {
            return Err(IndexError::unsupported("mp4_encrypted"));
        }
        if entry.len() < 28 {
            return Err(IndexError::unsupported("mp4_invalid_audio_stsd"));
        }
        let sound_ver = u16::from_be_bytes([entry[8], entry[9]]);
        cfg.channels = u16::from_be_bytes([entry[16], entry[17]]);
        cfg.sample_size = u16::from_be_bytes([entry[18], entry[19]]);
        cfg.sample_rate = u32::from_be_bytes([entry[24], entry[25], entry[26], entry[27]]) >> 16;
        let child_off = match sound_ver {
            0 => 28usize,
            1 => 44usize,
            2 => {
                if entry.len() < 64 {
                    return Err(IndexError::unsupported("mp4_invalid_audio_stsd"));
                }
                let sr_bits = u64::from_be_bytes([
                    entry[28], entry[29], entry[30], entry[31], entry[32], entry[33], entry[34],
                    entry[35],
                ]);
                if sr_bits != 0 {
                    let sr = f64::from_bits(sr_bits);
                    if sr > 0.0 && sr.is_finite() {
                        cfg.sample_rate = sr.round() as u32;
                    }
                }
                let ch = u32::from_be_bytes([entry[36], entry[37], entry[38], entry[39]]);
                if ch > 0 && ch <= 64 {
                    cfg.channels = ch as u16;
                }
                64usize
            }
            _ => return Err(IndexError::unsupported("mp4_unsupported_audio_stsd_version")),
        };
        if child_off > entry.len() {
            return Err(IndexError::unsupported("mp4_invalid_audio_stsd"));
        }
        let children = &entry[child_off..];
        let mut found_cfg = false;
        walk_mp4_boxes(children, |child| {
            if &child.typ == b"sinf" {
                return Err(IndexError::unsupported("mp4_encrypted"));
            }
            match &fourcc {
                b"mp4a" => {
                    if &child.typ == b"esds" {
                        let Some((asc, obj_type)) = parse_esds_full_box(child.payload) else {
                            return Err(IndexError::unsupported("mp4_unsupported_audio_codec"));
                        };
                        if obj_type != 0x40 || asc.len() < 2 {
                            return Err(IndexError::unsupported("mp4_unsupported_audio_codec"));
                        }
                        cfg.codec = Codec::Aac;
                        cfg.codec_config = asc;
                        found_cfg = true;
                    }
                }
                b"Opus" => {
                    if &child.typ == b"dOps" {
                        let dops = opus_head_to_dops(child.payload)?;
                        cfg.codec = Codec::Opus;
                        cfg.channels = u16::from(dops[1]);
                        cfg.sample_rate = 48000;
                        cfg.codec_config = dops;
                        found_cfg = true;
                    }
                }
                b"ac-3" => {
                    if &child.typ == b"dac3" {
                        if child.payload.len() < 3 {
                            return Err(IndexError::unsupported("ac3_invalid_dac3"));
                        }
                        cfg.codec = Codec::Ac3;
                        cfg.codec_config = child.payload[..3].to_vec();
                        found_cfg = true;
                    }
                }
                b"ec-3" => {
                    if &child.typ == b"dec3" {
                        if child.payload.len() < 5 {
                            return Err(IndexError::unsupported("eac3_invalid_dec3"));
                        }
                        cfg.codec = Codec::Eac3;
                        cfg.codec_config = child.payload.to_vec();
                        found_cfg = true;
                    }
                }
                b"fLaC" => {
                    if &child.typ == b"dfLa" {
                        let dfla = build_dfla_payload(child.payload)?;
                        if let Some((sr, ch, bd)) = parse_flac_metadata(&dfla) {
                            cfg.sample_rate = sr;
                            cfg.channels = ch;
                            cfg.sample_size = bd;
                        }
                        cfg.codec = Codec::Flac;
                        cfg.codec_config = dfla;
                        found_cfg = true;
                    }
                }
                _ => {}
            }
            Ok(())
        })?;
        if !found_cfg {
            return Err(IndexError::unsupported("mp4_unsupported_audio_codec"));
        }
        if cfg.sample_rate == 0 {
            cfg.sample_rate = cfg.timescale;
        }
        return Ok(());
    }

    Err(IndexError::unsupported("mp4_unsupported_handler"))
}

fn parse_esds_full_box(payload: &[u8]) -> Option<(Vec<u8>, u8)> {
    if payload.len() < 8 {
        return None;
    }
    let b = &payload[4..];
    let mut pos = 0usize;
    let read_len = |pos: &mut usize| -> Option<usize> {
        let mut val = 0usize;
        for _ in 0..4 {
            if *pos >= b.len() {
                return None;
            }
            let cur = b[*pos];
            *pos += 1;
            val = (val << 7) | usize::from(cur & 0x7F);
            if (cur & 0x80) == 0 {
                return Some(val);
            }
        }
        Some(val)
    };

    if pos >= b.len() || b[pos] != 0x03 {
        return None;
    }
    pos += 1;
    read_len(&mut pos)?;
    if pos + 3 > b.len() {
        return None;
    }
    let flags = b[pos + 2];
    pos += 3;
    if (flags & 0x80) != 0 {
        pos += 2;
    }
    if (flags & 0x40) != 0 {
        if pos >= b.len() {
            return None;
        }
        pos += 1 + usize::from(b[pos]);
    }
    if (flags & 0x20) != 0 {
        pos += 2;
    }
    if pos >= b.len() || b[pos] != 0x04 {
        return None;
    }
    pos += 1;
    read_len(&mut pos)?;
    if pos + 13 > b.len() {
        return None;
    }
    let object_type = b[pos];
    pos += 13;
    if object_type != 0x40 {
        return Some((Vec::new(), object_type));
    }
    if pos >= b.len() || b[pos] != 0x05 {
        return None;
    }
    pos += 1;
    let asc_len = read_len(&mut pos)?;
    if asc_len < 2 || pos + asc_len > b.len() {
        return None;
    }
    Some((b[pos..pos + asc_len].to_vec(), object_type))
}

fn parse_stsz_box(b: &[u8], mem_so_far: usize) -> Result<(u32, u32, Vec<u32>, usize), IndexError> {
    if b.len() < 12 {
        return Err(IndexError::unsupported("mp4_invalid_stsz"));
    }
    let const_size = u32::from_be_bytes([b[4], b[5], b[6], b[7]]);
    let sample_count = u32::from_be_bytes([b[8], b[9], b[10], b[11]]);
    if const_size != 0 {
        return Ok((const_size, sample_count, Vec::new(), 0));
    }
    let need = 12u64 + u64::from(sample_count) * 4;
    if (b.len() as u64) < need {
        return Err(IndexError::unsupported("mp4_truncated_stsz"));
    }
    let mem = (sample_count as usize).saturating_mul(4);
    if mem_so_far.saturating_add(mem) > MAX_INDEX_MEMORY_BYTES {
        return Err(IndexError::unsupported("mp4_index_too_large"));
    }
    let mut sizes = Vec::with_capacity(sample_count as usize);
    let mut off = 12usize;
    for _ in 0..sample_count {
        sizes.push(u32::from_be_bytes([b[off], b[off + 1], b[off + 2], b[off + 3]]));
        off += 4;
    }
    Ok((0, sample_count, sizes, mem))
}

fn parse_stco_box(b: &[u8], mem_so_far: usize) -> Result<(Vec<u32>, usize), IndexError> {
    if b.len() < 8 {
        return Err(IndexError::unsupported("mp4_invalid_stco"));
    }
    let count = u32::from_be_bytes([b[4], b[5], b[6], b[7]]);
    if (b.len() as u64) < 8 + u64::from(count) * 4 {
        return Err(IndexError::unsupported("mp4_truncated_stco"));
    }
    let mem = (count as usize).saturating_mul(4);
    if mem_so_far.saturating_add(mem) > MAX_INDEX_MEMORY_BYTES {
        return Err(IndexError::unsupported("mp4_index_too_large"));
    }
    let mut offsets = Vec::with_capacity(count as usize);
    let mut off = 8usize;
    for _ in 0..count {
        offsets.push(u32::from_be_bytes([b[off], b[off + 1], b[off + 2], b[off + 3]]));
        off += 4;
    }
    Ok((offsets, mem))
}

fn parse_co64_box(b: &[u8], mem_so_far: usize) -> Result<(Vec<u64>, usize), IndexError> {
    if b.len() < 8 {
        return Err(IndexError::unsupported("mp4_invalid_co64"));
    }
    let count = u32::from_be_bytes([b[4], b[5], b[6], b[7]]);
    if (b.len() as u64) < 8 + u64::from(count) * 8 {
        return Err(IndexError::unsupported("mp4_truncated_co64"));
    }
    let mem = (count as usize).saturating_mul(8);
    if mem_so_far.saturating_add(mem) > MAX_INDEX_MEMORY_BYTES {
        return Err(IndexError::unsupported("mp4_index_too_large"));
    }
    let mut offsets = Vec::with_capacity(count as usize);
    let mut off = 8usize;
    for _ in 0..count {
        offsets.push(u64::from_be_bytes([
            b[off],
            b[off + 1],
            b[off + 2],
            b[off + 3],
            b[off + 4],
            b[off + 5],
            b[off + 6],
            b[off + 7],
        ]));
        off += 8;
    }
    Ok((offsets, mem))
}

fn parse_stsc_box(b: &[u8], mem_so_far: usize) -> Result<(Vec<Mp4StscEntry>, usize), IndexError> {
    if b.len() < 8 {
        return Err(IndexError::unsupported("mp4_invalid_stsc"));
    }
    let count = u32::from_be_bytes([b[4], b[5], b[6], b[7]]);
    if count == 0 || (b.len() as u64) < 8 + u64::from(count) * 12 {
        return Err(IndexError::unsupported("mp4_truncated_stsc"));
    }
    let mem = (count as usize).saturating_mul(12);
    if mem_so_far.saturating_add(mem) > MAX_INDEX_MEMORY_BYTES {
        return Err(IndexError::unsupported("mp4_index_too_large"));
    }
    let mut entries: Vec<Mp4StscEntry> = Vec::with_capacity(count as usize);
    let mut off = 8usize;
    let mut cum_samples: u64 = 0;
    for i in 0..count as usize {
        let first_chunk = u32::from_be_bytes([b[off], b[off + 1], b[off + 2], b[off + 3]]);
        let spc = u32::from_be_bytes([b[off + 4], b[off + 5], b[off + 6], b[off + 7]]);
        off += 12;
        if first_chunk == 0 || spc == 0 || (i > 0 && first_chunk <= entries[i - 1].first_chunk) {
            return Err(IndexError::unsupported("mp4_invalid_stsc"));
        }
        if i > 0 {
            let prev = &entries[i - 1];
            let chunks_in_prev = u64::from(first_chunk - prev.first_chunk);
            cum_samples += chunks_in_prev * u64::from(prev.samples_per_chunk);
            if cum_samples > u64::from(u32::MAX) {
                return Err(IndexError::unsupported("mp4_invalid_stsc"));
            }
        }
        entries.push(Mp4StscEntry {
            first_chunk,
            samples_per_chunk: spc,
            first_sample: cum_samples as u32,
        });
    }
    Ok((entries, mem))
}

fn parse_stts_box(
    b: &[u8],
    mem_so_far: usize,
) -> Result<(Vec<Mp4SttsEntry>, Vec<Mp4TimeCheckpoint>, i64, usize), IndexError> {
    if b.len() < 8 {
        return Err(IndexError::unsupported("mp4_invalid_stts"));
    }
    let count = u32::from_be_bytes([b[4], b[5], b[6], b[7]]);
    if (b.len() as u64) < 8 + u64::from(count) * 8 {
        return Err(IndexError::unsupported("mp4_truncated_stts"));
    }
    let mut mem = (count as usize).saturating_mul(8);
    if mem_so_far.saturating_add(mem) > MAX_INDEX_MEMORY_BYTES {
        return Err(IndexError::unsupported("mp4_index_too_large"));
    }
    let mut entries = Vec::with_capacity(count as usize);
    let mut off = 8usize;
    for _ in 0..count {
        let cnt = u32::from_be_bytes([b[off], b[off + 1], b[off + 2], b[off + 3]]);
        let delta = u32::from_be_bytes([b[off + 4], b[off + 5], b[off + 6], b[off + 7]]);
        off += 8;
        if cnt == 0 {
            continue;
        }
        entries.push(Mp4SttsEntry { count: cnt, delta });
    }

    let mut checkpoints = Vec::new();
    let mut cur_sample = 0u32;
    let mut cur_dts = 0i64;
    let mut next_ck = 0u32;
    for (i, e) in entries.iter().enumerate() {
        let Some(run_end) = cur_sample.checked_add(e.count) else {
            return Err(IndexError::unsupported("mp4_invalid_stts"));
        };
        while next_ck < run_end {
            let in_run = next_ck - cur_sample;
            checkpoints.push(Mp4TimeCheckpoint {
                sample_idx: next_ck,
                entry_idx: i as u32,
                entry_offset: in_run,
                cum_dts: cur_dts + i64::from(in_run) * i64::from(e.delta),
            });
            if mem_so_far + mem + checkpoints.len() * 24 > MAX_INDEX_MEMORY_BYTES {
                return Err(IndexError::unsupported("mp4_index_too_large"));
            }
            if next_ck > u32::MAX - MP4_TIME_CHECKPOINT_INTERVAL {
                next_ck = u32::MAX;
                break;
            }
            next_ck += MP4_TIME_CHECKPOINT_INTERVAL;
        }
        cur_sample = run_end;
        cur_dts += i64::from(e.count) * i64::from(e.delta);
    }
    mem += checkpoints.len() * 24;
    Ok((entries, checkpoints, cur_dts, mem))
}

fn parse_ctts_box(
    b: &[u8],
    mem_so_far: usize,
) -> Result<(Vec<Mp4CttsEntry>, Vec<Mp4CtsCheckpoint>, usize), IndexError> {
    if b.len() < 8 {
        return Err(IndexError::unsupported("mp4_invalid_ctts"));
    }
    let count = u32::from_be_bytes([b[4], b[5], b[6], b[7]]);
    if (b.len() as u64) < 8 + u64::from(count) * 8 {
        return Err(IndexError::unsupported("mp4_truncated_ctts"));
    }
    let mut mem = (count as usize).saturating_mul(8);
    if mem_so_far.saturating_add(mem) > MAX_INDEX_MEMORY_BYTES {
        return Err(IndexError::unsupported("mp4_index_too_large"));
    }
    let mut entries = Vec::with_capacity(count as usize);
    let mut off = 8usize;
    for _ in 0..count {
        let cnt = u32::from_be_bytes([b[off], b[off + 1], b[off + 2], b[off + 3]]);
        let cts = i32::from_be_bytes([b[off + 4], b[off + 5], b[off + 6], b[off + 7]]);
        off += 8;
        if cnt == 0 {
            continue;
        }
        entries.push(Mp4CttsEntry {
            count: cnt,
            offset: cts,
        });
    }

    let mut checkpoints = Vec::new();
    let mut cur_sample = 0u32;
    let mut next_ck = 0u32;
    for (i, e) in entries.iter().enumerate() {
        let Some(run_end) = cur_sample.checked_add(e.count) else {
            return Err(IndexError::unsupported("mp4_invalid_ctts"));
        };
        while next_ck < run_end {
            checkpoints.push(Mp4CtsCheckpoint {
                sample_idx: next_ck,
                entry_idx: i as u32,
                entry_offset: next_ck - cur_sample,
            });
            if mem_so_far + mem + checkpoints.len() * 12 > MAX_INDEX_MEMORY_BYTES {
                return Err(IndexError::unsupported("mp4_index_too_large"));
            }
            if next_ck > u32::MAX - MP4_TIME_CHECKPOINT_INTERVAL {
                next_ck = u32::MAX;
                break;
            }
            next_ck += MP4_TIME_CHECKPOINT_INTERVAL;
        }
        cur_sample = run_end;
    }
    mem += checkpoints.len() * 12;
    Ok((entries, checkpoints, mem))
}

fn parse_stss_box(b: &[u8], mem_so_far: usize) -> Result<(Vec<u32>, usize), IndexError> {
    if b.len() < 8 {
        return Err(IndexError::unsupported("mp4_invalid_stss"));
    }
    let count = u32::from_be_bytes([b[4], b[5], b[6], b[7]]);
    if (b.len() as u64) < 8 + u64::from(count) * 4 {
        return Err(IndexError::unsupported("mp4_truncated_stss"));
    }
    let mem = (count as usize).saturating_mul(4);
    if mem_so_far.saturating_add(mem) > MAX_INDEX_MEMORY_BYTES {
        return Err(IndexError::unsupported("mp4_index_too_large"));
    }
    let mut syncs = Vec::with_capacity(count as usize);
    let mut off = 8usize;
    for _ in 0..count {
        syncs.push(u32::from_be_bytes([b[off], b[off + 1], b[off + 2], b[off + 3]]));
        off += 4;
    }
    Ok((syncs, mem))
}

impl Mp4TrackTable {
    fn chunk_offset(&self, chunk_idx: u32) -> Option<i64> {
        let i = chunk_idx as usize;
        if !self.co64.is_empty() {
            self.co64.get(i).map(|&v| v as i64)
        } else {
            self.stco32.get(i).map(|&v| i64::from(v))
        }
    }

    fn dts_at(&self, idx: usize) -> i64 {
        if idx == 0 || self.stts.is_empty() {
            return 0;
        }
        let u_idx = idx as u32;
        let ck_idx = (u_idx / MP4_TIME_CHECKPOINT_INTERVAL) as usize;
        let (mut e_idx, mut e_off, mut cur_sample, mut dts) = if ck_idx < self.stts_checkpts.len() {
            let ck = self.stts_checkpts[ck_idx];
            (ck.entry_idx as usize, ck.entry_offset, ck.sample_idx, ck.cum_dts)
        } else if let Some(ck) = self.stts_checkpts.last() {
            (ck.entry_idx as usize, ck.entry_offset, ck.sample_idx, ck.cum_dts)
        } else {
            (0usize, 0u32, 0u32, 0i64)
        };
        while e_idx < self.stts.len() && cur_sample < u_idx {
            let avail = self.stts[e_idx].count - e_off;
            let need = u_idx - cur_sample;
            if need < avail {
                dts += i64::from(need) * i64::from(self.stts[e_idx].delta);
                return dts;
            }
            dts += i64::from(avail) * i64::from(self.stts[e_idx].delta);
            cur_sample += avail;
            e_idx += 1;
            e_off = 0;
        }
        dts
    }

    fn cts_at(&self, idx: usize) -> i32 {
        if self.ctts.is_empty() {
            return 0;
        }
        let u_idx = idx as u32;
        let ck_idx = (u_idx / MP4_TIME_CHECKPOINT_INTERVAL) as usize;
        let (mut e_idx, mut e_off, mut cur_sample) = if ck_idx < self.ctts_checkpts.len() {
            let ck = self.ctts_checkpts[ck_idx];
            (ck.entry_idx as usize, ck.entry_offset, ck.sample_idx)
        } else if let Some(ck) = self.ctts_checkpts.last() {
            (ck.entry_idx as usize, ck.entry_offset, ck.sample_idx)
        } else {
            (0usize, 0u32, 0u32)
        };
        while e_idx < self.ctts.len() {
            let avail = self.ctts[e_idx].count - e_off;
            if u_idx < cur_sample + avail {
                return self.ctts[e_idx].offset;
            }
            cur_sample += avail;
            e_idx += 1;
            e_off = 0;
        }
        0
    }

    fn locate_sample_chunk(&self, sample_idx: u32) -> Option<(u32, u32, u32)> {
        if self.stsc.is_empty() || sample_idx >= self.sample_count {
            return None;
        }
        let pos = self.stsc.partition_point(|e| e.first_sample <= sample_idx);
        if pos == 0 {
            return None;
        }
        let e = self.stsc[pos - 1];
        let rel = sample_idx - e.first_sample;
        let chunk_delta = rel / e.samples_per_chunk;
        let chunk_idx = (e.first_chunk - 1) + chunk_delta;
        let chunk_first_sample = e.first_sample + chunk_delta * e.samples_per_chunk;
        Some((chunk_idx, chunk_first_sample, e.samples_per_chunk))
    }

    fn sample_offset_and_size(&self, idx: usize) -> Result<(i64, u32), IndexError> {
        if (idx as u32) >= self.sample_count {
            return Err(IndexError::unsupported("mp4_sample_out_of_range"));
        }
        let (chunk_idx, chunk_first_sample, _) = self
            .locate_sample_chunk(idx as u32)
            .ok_or_else(|| IndexError::unsupported("mp4_invalid_stsc_lookup"))?;
        let base = self
            .chunk_offset(chunk_idx)
            .ok_or_else(|| IndexError::unsupported("mp4_chunk_out_of_range"))?;
        if self.const_size != 0 {
            let off = base + i64::from((idx as u32) - chunk_first_sample) * i64::from(self.const_size);
            return Ok((off, self.const_size));
        }
        let mut off = base;
        for s in (chunk_first_sample as usize)..idx {
            off += i64::from(self.sample_sizes[s]);
        }
        Ok((off, self.sample_sizes[idx]))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn make_elst_v0_single(seg_dur: u32, media_time: i32) -> Vec<u8> {
        let mut b = Vec::with_capacity(20);
        b.extend_from_slice(&[0u8, 0, 0, 0]); // version=0, flags=0
        b.extend_from_slice(&1u32.to_be_bytes());
        b.extend_from_slice(&seg_dur.to_be_bytes());
        b.extend_from_slice(&media_time.to_be_bytes());
        b.extend_from_slice(&1i16.to_be_bytes());
        b.extend_from_slice(&0i16.to_be_bytes());
        b
    }

    fn make_elst_v0_delay(delay_dur: u32, seg_dur: u32, media_time: i32) -> Vec<u8> {
        let mut b = Vec::with_capacity(32);
        b.extend_from_slice(&[0u8, 0, 0, 0]); // version=0, flags=0
        b.extend_from_slice(&2u32.to_be_bytes());
        b.extend_from_slice(&delay_dur.to_be_bytes());
        b.extend_from_slice(&(-1i32).to_be_bytes());
        b.extend_from_slice(&1i16.to_be_bytes());
        b.extend_from_slice(&0i16.to_be_bytes());
        b.extend_from_slice(&seg_dur.to_be_bytes());
        b.extend_from_slice(&media_time.to_be_bytes());
        b.extend_from_slice(&1i16.to_be_bytes());
        b.extend_from_slice(&0i16.to_be_bytes());
        b
    }

    fn make_track_table(timescale: u32, ctts_offsets: &[i32], raw_elst: Vec<u8>) -> Mp4TrackTable {
        let mut cfg = TrackConfig::default();
        cfg.timescale = timescale;
        let ctts = ctts_offsets
            .iter()
            .map(|&offset| Mp4CttsEntry { count: 1, offset })
            .collect();
        Mp4TrackTable {
            cfg,
            sample_count: ctts_offsets.len() as u32,
            const_size: 0,
            sample_sizes: Vec::new(),
            stco32: Vec::new(),
            co64: Vec::new(),
            stsc: Vec::new(),
            stss: Vec::new(),
            has_stss: false,
            stts: Vec::new(),
            stts_checkpts: Vec::new(),
            ctts,
            ctts_checkpts: Vec::new(),
            total_duration: 0,
            edit_shift: 0,
            dts_shift: 0,
            cts_shift: 0,
            raw_elst,
        }
    }

    #[test]
    fn resolve_elst_bpyramid_2_bframes_keeps_non_negative_cts() {
        // libx264 24fps (timescale 12288, dur 512) with 2-frame B-pyramid delay:
        // ctts = [1024, 2560, 1024, 0, 512], elst media_time = 1024.
        let mut t = make_track_table(12288, &[1024, 2560, 1024, 0, 512], make_elst_v0_single(8000, 1024));
        resolve_elst(&mut t, 1000).expect("resolve_elst");
        assert_eq!(t.edit_shift, -1024);
        assert_eq!(t.cts_shift, 0);
        assert_eq!(t.dts_shift, -1024);
        assert_eq!(t.dts_shift + i64::from(t.cts_shift), t.edit_shift);
        for e in &t.ctts {
            assert!(e.offset + t.cts_shift >= 0);
        }
    }

    #[test]
    fn resolve_elst_2_bframes_positive_min_ctts_splits_shift() {
        // 2 B-frames without pyramid: ctts = [1024, 2048, 512, 512], elst media_time = 1024.
        // Absorbs 512 into cts_shift (-512) and puts remaining -512 into dts_shift.
        let mut t = make_track_table(12288, &[1024, 2048, 512, 512], make_elst_v0_single(8000, 1024));
        resolve_elst(&mut t, 1000).expect("resolve_elst");
        assert_eq!(t.edit_shift, -1024);
        assert_eq!(t.cts_shift, -512);
        assert_eq!(t.dts_shift, -512);
        assert_eq!(t.dts_shift + i64::from(t.cts_shift), t.edit_shift);
        for e in &t.ctts {
            assert!(e.offset + t.cts_shift >= 0);
        }
    }

    #[test]
    fn resolve_elst_1_bframe_absorbed_into_cts_shift() {
        // 1 B-frame: ctts = [512, 1024, 512], elst media_time = 512.
        // Entire -512 edit_shift fits into cts_shift without producing negative CTOs.
        let mut t = make_track_table(12288, &[512, 1024, 512], make_elst_v0_single(8000, 512));
        resolve_elst(&mut t, 1000).expect("resolve_elst");
        assert_eq!(t.edit_shift, -512);
        assert_eq!(t.cts_shift, -512);
        assert_eq!(t.dts_shift, 0);
        assert_eq!(t.dts_shift + i64::from(t.cts_shift), t.edit_shift);
        for e in &t.ctts {
            assert!(e.offset + t.cts_shift >= 0);
        }
    }

    #[test]
    fn resolve_elst_aac_priming_without_ctts() {
        // AAC 48kHz priming: no ctts, elst media_time = 1024 samples.
        let mut t = make_track_table(48000, &[], make_elst_v0_single(8000, 1024));
        resolve_elst(&mut t, 1000).expect("resolve_elst");
        assert_eq!(t.edit_shift, -1024);
        assert_eq!(t.cts_shift, 0);
        assert_eq!(t.dts_shift, -1024);
    }

    #[test]
    fn resolve_elst_positive_empty_delay_uses_dts_shift() {
        // 2-entry elst: +500ms empty delay at 25kHz -> edit_shift = +12500.
        let mut t = make_track_table(25000, &[1000, 2000, -500, 0], make_elst_v0_delay(500, 8000, 0));
        resolve_elst(&mut t, 1000).expect("resolve_elst");
        assert_eq!(t.edit_shift, 12500);
        assert_eq!(t.dts_shift, 12500);
        assert_eq!(t.cts_shift, 0);
    }
}
