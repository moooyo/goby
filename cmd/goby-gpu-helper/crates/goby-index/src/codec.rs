use super::types::{
    ContainerTables, IndexError, MkvMultiAudioIndex, Mp4MultiAudioIndex, Mp4TrackTable,
    MultiAudioIndex, TrackConfig, MAX_INDEX_MEMORY_BYTES, MAX_MKV_HEADER_ELEMENT_BYTES,
};

pub const INDEX_FORMAT_VERSION: u16 = 2;

const INDEX_HEADER_SIZE: usize = 64;
const INDEX_TOC_ENTRY_SIZE: usize = 16;
const INDEX_MAX_AUDIO_TRACKS: usize = 64;
const INDEX_MAX_SUBTITLE_TRACKS: usize = 128;
const INDEX_MAX_KEYFRAMES: usize = 500_000;
const INDEX_MAX_MKV_CUES: usize = 500_000;
const INDEX_MAX_CODEC_CONFIG: usize = 1 << 20;

const INDEX_CONTAINER_MP4: u8 = 1;
const INDEX_CONTAINER_MKV: u8 = 2;

const INDEX_SECTION_SUMMARY: u16 = 1;
const INDEX_SECTION_CONTAINER_TABLES: u16 = 2;

const INDEX_CODEC_RAW: u8 = 0;

const INDEX_MAGIC_BYTES: [u8; 4] = *b"GBIX";

/// CRC32C (Castagnoli, reflected polynomial 0x82F63B78) matching Go `crc32.Castagnoli`.
pub fn crc32c(data: &[u8]) -> u32 {
    crc32c_update(0, data)
}

fn crc32c_update(prev: u32, data: &[u8]) -> u32 {
    const POLY: u32 = 0x82F6_3B78;
    const TABLE: [u32; 256] = {
        let mut t = [0u32; 256];
        let mut i = 0usize;
        while i < 256 {
            let mut c = i as u32;
            let mut k = 0;
            while k < 8 {
                if (c & 1) != 0 {
                    c = POLY ^ (c >> 1);
                } else {
                    c >>= 1;
                }
                k += 1;
            }
            t[i] = c;
            i += 1;
        }
        t
    };

    let mut crc = !prev;
    for &b in data {
        crc = TABLE[((crc as u8) ^ b) as usize] ^ (crc >> 8);
    }
    !crc
}

struct BinWriter {
    buf: Vec<u8>,
}

impl BinWriter {
    fn new() -> Self {
        Self { buf: Vec::new() }
    }

    fn put_byte(&mut self, b: u8) {
        self.buf.push(b);
    }

    fn put_uvarint(&mut self, mut v: u64) {
        while v >= 0x80 {
            self.buf.push((v as u8) | 0x80);
            v >>= 7;
        }
        self.buf.push(v as u8);
    }

    fn put_svarint(&mut self, v: i64) {
        let mut ux = (v as u64) << 1;
        if v < 0 {
            ux = !ux;
        }
        self.put_uvarint(ux);
    }

    fn put_bytes(&mut self, b: &[u8]) {
        self.put_uvarint(b.len() as u64);
        self.buf.extend_from_slice(b);
    }

    fn put_string(&mut self, s: &str) {
        self.put_bytes(s.as_bytes());
    }

    fn put_delta_u32(&mut self, vals: &[u32]) {
        let mut prev: i64 = 0;
        for &v in vals {
            let cur = i64::from(v);
            self.put_svarint(cur - prev);
            prev = cur;
        }
    }
}

/// Serializes `idx` into the exact binary `goby.idx.v2` wire format decoded by
/// Go `internal/kernel/cmaf.UnmarshalMultiAudioIndex`.
pub fn marshal_multi_audio_index(
    idx: &MultiAudioIndex,
    source_mtime_ns: i64,
) -> Result<Vec<u8>, IndexError> {
    if idx.audio_tracks.len() > INDEX_MAX_AUDIO_TRACKS {
        return Err(IndexError::unsupported("too_many_audio_tracks"));
    }
    if idx.subtitle_tracks.len() > INDEX_MAX_SUBTITLE_TRACKS {
        return Err(IndexError::unsupported("too_many_subtitle_tracks"));
    }
    if idx.keyframes.len() > INDEX_MAX_KEYFRAMES {
        return Err(IndexError::unsupported("too_many_keyframes"));
    }
    if idx.video_track_idx < -1 {
        return Err(IndexError::unsupported("invalid_video_track_idx"));
    }
    if (idx.video_track_idx >= 0) != idx.video_track.is_some() {
        return Err(IndexError::unsupported("video_track_presence_mismatch"));
    }

    let (container_kind, source_file_size) = match &idx.tables {
        ContainerTables::Mp4(m) => (INDEX_CONTAINER_MP4, m.file_size),
        ContainerTables::Mkv(m) => (INDEX_CONTAINER_MKV, m.file_size),
    };
    if source_file_size <= 0 {
        return Err(IndexError::unsupported("non_positive_source_file_size"));
    }

    let sec1_raw = encode_summary_section(idx)?;
    if sec1_raw.len() > MAX_INDEX_MEMORY_BYTES {
        return Err(IndexError::unsupported("summary_section_too_large"));
    }

    let sec2_raw = match &idx.tables {
        ContainerTables::Mp4(m) => encode_mp4_tables_section(idx, m)?,
        ContainerTables::Mkv(m) => encode_mkv_tables_section(idx, m)?,
    };
    if sec2_raw.len() > MAX_INDEX_MEMORY_BYTES {
        return Err(IndexError::unsupported("container_tables_too_large"));
    }

    const SECTION_COUNT: usize = 2;
    let toc_start = INDEX_HEADER_SIZE;
    let toc_len = SECTION_COUNT * INDEX_TOC_ENTRY_SIZE;
    let sec1_off = toc_start + toc_len;
    let sec2_off = sec1_off + sec1_raw.len();
    let total_len = sec2_off + sec2_raw.len();
    if total_len > u32::MAX as usize {
        return Err(IndexError::unsupported("encoded_index_too_large"));
    }

    let payload_crc = crc32c_update(crc32c(&sec1_raw), &sec2_raw);

    let mut out = vec![0u8; total_len];
    out[0x00..0x04].copy_from_slice(&INDEX_MAGIC_BYTES);
    out[0x04..0x06].copy_from_slice(&INDEX_FORMAT_VERSION.to_le_bytes());
    out[0x06..0x08].copy_from_slice(&0u16.to_le_bytes()); // flags = 0 (Go builds PrebuiltInits in RAM)
    out[0x08] = container_kind;
    out[0x09] = SECTION_COUNT as u8;
    out[0x0A..0x0C].copy_from_slice(&0u16.to_le_bytes());
    // 0x0C..0x10 header_crc32c populated after header & TOC
    out[0x10..0x18].copy_from_slice(&(source_file_size as u64).to_le_bytes());
    out[0x18..0x20].copy_from_slice(&(source_mtime_ns as u64).to_le_bytes());
    out[0x20..0x28].copy_from_slice(&(idx.duration_ms as u64).to_le_bytes());
    out[0x28..0x30].copy_from_slice(&(idx.origin_ms as u64).to_le_bytes());
    out[0x30..0x34].copy_from_slice(&(idx.video_track_idx as u32).to_le_bytes());
    out[0x34..0x38].copy_from_slice(&(idx.audio_tracks.len() as u32).to_le_bytes());
    out[0x38..0x40].copy_from_slice(&u64::from(payload_crc).to_le_bytes());

    let toc = [
        (
            INDEX_SECTION_SUMMARY,
            INDEX_CODEC_RAW,
            sec1_off as u32,
            sec1_raw.len() as u32,
            sec1_raw.len() as u32,
        ),
        (
            INDEX_SECTION_CONTAINER_TABLES,
            INDEX_CODEC_RAW,
            sec2_off as u32,
            sec2_raw.len() as u32,
            sec2_raw.len() as u32,
        ),
    ];
    for (i, (sec_type, codec, offset, enc_len, dec_len)) in toc.into_iter().enumerate() {
        let off = toc_start + i * INDEX_TOC_ENTRY_SIZE;
        out[off..off + 2].copy_from_slice(&sec_type.to_le_bytes());
        out[off + 2] = codec;
        out[off + 3] = 0;
        out[off + 4..off + 8].copy_from_slice(&offset.to_le_bytes());
        out[off + 8..off + 12].copy_from_slice(&enc_len.to_le_bytes());
        out[off + 12..off + 16].copy_from_slice(&dec_len.to_le_bytes());
    }

    let hdr_crc = crc32c(&out[0x10..toc_start + toc_len]);
    out[0x0C..0x10].copy_from_slice(&hdr_crc.to_le_bytes());

    out[sec1_off..sec2_off].copy_from_slice(&sec1_raw);
    out[sec2_off..].copy_from_slice(&sec2_raw);
    Ok(out)
}

fn encode_summary_section(idx: &MultiAudioIndex) -> Result<Vec<u8>, IndexError> {
    let mut w = BinWriter::new();
    if let Some(ref vcfg) = idx.video_track {
        encode_track_config(&mut w, vcfg, true)?;
    }

    for tr in &idx.audio_tracks {
        if tr.container_track_index < 0 {
            return Err(IndexError::unsupported("negative_audio_track_idx"));
        }
        w.put_uvarint(tr.container_track_index as u64);
        w.put_uvarint(tr.track_number);
        w.put_byte(if tr.cmaf_muxable { 1 } else { 0 });
        w.put_string(&tr.codec_id);
        w.put_string(&tr.title);
        encode_track_config(&mut w, &tr.config, tr.cmaf_muxable)?;
    }

    w.put_uvarint(idx.subtitle_tracks.len() as u64);
    for st in &idx.subtitle_tracks {
        if st.container_track_index < 0 {
            return Err(IndexError::unsupported("negative_subtitle_track_idx"));
        }
        if st.codec_private.len() > INDEX_MAX_CODEC_CONFIG {
            return Err(IndexError::unsupported("subtitle_codec_private_too_large"));
        }
        w.put_uvarint(st.container_track_index as u64);
        w.put_uvarint(st.track_number);
        w.put_string(&st.codec_id);
        w.put_string(&st.language);
        w.put_string(&st.title);
        let mut st_flags = 0u8;
        if st.is_default {
            st_flags |= 1 << 0;
        }
        if st.is_forced {
            st_flags |= 1 << 1;
        }
        w.put_byte(st_flags);
        w.put_uvarint(st.default_duration_ns);
        w.put_bytes(&st.codec_private);
    }

    w.put_uvarint(idx.global_max_reorder_depth as u64);
    w.put_svarint(idx.video_reorder_shift);

    w.put_uvarint(idx.keyframes.len() as u64);
    if !idx.keyframes.is_empty() {
        let mut prev_sample: i32 = 0;
        for kf in &idx.keyframes {
            if kf.sample_index < prev_sample {
                return Err(IndexError::unsupported("non_monotonic_keyframe_sample"));
            }
            w.put_uvarint((kf.sample_index - prev_sample) as u64);
            prev_sample = kf.sample_index;
        }
        let mut prev_pts: i64 = 0;
        for kf in &idx.keyframes {
            w.put_svarint(kf.pts - prev_pts);
            prev_pts = kf.pts;
        }
        for kf in &idx.keyframes {
            w.put_svarint(kf.dts - kf.pts);
        }
        let mut prev_time_ms: i64 = 0;
        for kf in &idx.keyframes {
            w.put_svarint(kf.time_ms - prev_time_ms);
            prev_time_ms = kf.time_ms;
        }
        let mut prev_offset: i64 = 0;
        for kf in &idx.keyframes {
            if kf.offset < prev_offset {
                return Err(IndexError::unsupported("non_monotonic_keyframe_offset"));
            }
            w.put_uvarint((kf.offset - prev_offset) as u64);
            prev_offset = kf.offset;
        }
    }

    Ok(w.buf)
}

fn encode_track_config(
    w: &mut BinWriter,
    cfg: &TrackConfig,
    require_cmaf_codec: bool,
) -> Result<(), IndexError> {
    if require_cmaf_codec {
        if !cfg.codec.is_valid_cmaf() {
            return Err(IndexError::unsupported("invalid_cmaf_track_codec"));
        }
    } else if !cfg.codec.is_any_audio() && !cfg.codec.is_valid_cmaf() {
        return Err(IndexError::unsupported("invalid_track_codec"));
    }

    w.put_uvarint(u64::from(cfg.track_id));
    w.put_string(cfg.codec.as_str());
    w.put_uvarint(u64::from(cfg.timescale));
    w.put_uvarint(cfg.duration);
    w.put_string(&cfg.language);

    w.put_uvarint(u64::from(cfg.width));
    w.put_uvarint(u64::from(cfg.height));
    w.put_uvarint(u64::from(cfg.pixel_aspect[0]));
    w.put_uvarint(u64::from(cfg.pixel_aspect[1]));
    if let Some(ref ci) = cfg.color_info {
        w.put_byte(1);
        w.put_uvarint(u64::from(ci.colour_primaries));
        w.put_uvarint(u64::from(ci.transfer_characteristics));
        w.put_uvarint(u64::from(ci.matrix_coefficients));
        w.put_byte(if ci.full_range { 1 } else { 0 });
    } else {
        w.put_byte(0);
    }

    w.put_string(&cfg.sample_entry_type);
    w.put_bytes(&cfg.mastering_display);
    w.put_bytes(&cfg.content_light_level);
    w.put_string(&cfg.dv_config_box_type);
    w.put_bytes(&cfg.dv_config);

    w.put_uvarint(u64::from(cfg.sample_rate));
    w.put_uvarint(u64::from(cfg.channels));
    w.put_uvarint(u64::from(cfg.sample_size));
    w.put_bytes(&cfg.codec_config);
    w.put_uvarint(u64::from(cfg.default_sample_duration));
    w.put_uvarint(u64::from(cfg.default_sample_size));
    if cfg.nal_length_size > 4 {
        return Err(IndexError::unsupported("invalid_nal_length_size"));
    }
    w.put_uvarint(cfg.nal_length_size as u64);
    Ok(())
}

fn encode_mp4_tables_section(
    idx: &MultiAudioIndex,
    m: &Mp4MultiAudioIndex,
) -> Result<Vec<u8>, IndexError> {
    let mut tables: Vec<&Mp4TrackTable> = Vec::with_capacity(1 + m.audios.len());
    if idx.video_track_idx >= 0 {
        let Some(ref v) = m.video else {
            return Err(IndexError::unsupported("missing_mp4_video_table"));
        };
        tables.push(v);
    }
    if m.audios.len() != idx.audio_tracks.len() {
        return Err(IndexError::unsupported("mp4_audio_table_count_mismatch"));
    }
    for a in &m.audios {
        tables.push(a);
    }

    let mut w = BinWriter::new();
    w.put_uvarint(u64::from(m.movie_timescale));
    w.put_uvarint(m.movie_duration);
    w.put_uvarint(tables.len() as u64);
    for tbl in tables {
        encode_mp4_track_table(&mut w, tbl)?;
    }
    Ok(w.buf)
}

fn encode_mp4_track_table(w: &mut BinWriter, tbl: &Mp4TrackTable) -> Result<(), IndexError> {
    w.put_uvarint(u64::from(tbl.sample_count));
    w.put_uvarint(u64::from(tbl.const_size));
    w.put_svarint(tbl.total_duration);
    w.put_svarint(tbl.edit_shift);
    w.put_svarint(tbl.dts_shift);
    w.put_svarint(i64::from(tbl.cts_shift));

    w.put_uvarint(tbl.stts.len() as u64);
    for e in &tbl.stts {
        w.put_uvarint(u64::from(e.count));
        w.put_uvarint(u64::from(e.delta));
    }

    w.put_uvarint(tbl.ctts.len() as u64);
    for e in &tbl.ctts {
        w.put_uvarint(u64::from(e.count));
        w.put_svarint(i64::from(e.offset));
    }

    w.put_uvarint(tbl.stsc.len() as u64);
    let mut prev_chunk = 0u32;
    for e in &tbl.stsc {
        if e.first_chunk <= prev_chunk || e.samples_per_chunk == 0 {
            return Err(IndexError::unsupported("invalid_stsc_entry"));
        }
        w.put_uvarint(u64::from(e.first_chunk - prev_chunk));
        w.put_uvarint(u64::from(e.samples_per_chunk));
        prev_chunk = e.first_chunk;
    }

    if tbl.has_stss {
        w.put_byte(1);
        w.put_uvarint(tbl.stss.len() as u64);
        w.put_delta_u32(&tbl.stss);
    } else {
        w.put_byte(0);
    }

    if !tbl.co64.is_empty() {
        w.put_byte(1);
        w.put_uvarint(tbl.co64.len() as u64);
        let mut prev = 0u64;
        for &off in &tbl.co64 {
            w.put_svarint(off.wrapping_sub(prev) as i64);
            prev = off;
        }
    } else {
        w.put_byte(0);
        w.put_uvarint(tbl.stco32.len() as u64);
        w.put_delta_u32(&tbl.stco32);
    }

    if tbl.const_size == 0 {
        if tbl.sample_sizes.len() != tbl.sample_count as usize {
            return Err(IndexError::unsupported("sample_sizes_length_mismatch"));
        }
        w.put_delta_u32(&tbl.sample_sizes);
    }
    Ok(())
}

fn encode_mkv_tables_section(
    idx: &MultiAudioIndex,
    m: &MkvMultiAudioIndex,
) -> Result<Vec<u8>, IndexError> {
    if m.seg_data_offset < 0 || m.seg_end_offset < m.seg_data_offset || m.timestamp_scale == 0 {
        return Err(IndexError::unsupported("invalid_mkv_segment_bounds"));
    }
    if idx.video_track_idx >= 0 && m.video.is_none() {
        return Err(IndexError::unsupported("missing_mkv_video_info"));
    }
    if m.audios.len() != idx.audio_tracks.len() {
        return Err(IndexError::unsupported("mkv_audio_info_count_mismatch"));
    }
    if m.cues.len() > INDEX_MAX_MKV_CUES {
        return Err(IndexError::unsupported("too_many_mkv_cues"));
    }
    if m.raw_header.len() > MAX_MKV_HEADER_ELEMENT_BYTES {
        return Err(IndexError::unsupported("mkv_raw_header_too_large"));
    }

    let mut w = BinWriter::new();
    w.put_uvarint(m.seg_data_offset as u64);
    w.put_uvarint(m.seg_end_offset as u64);
    w.put_uvarint(m.timestamp_scale);

    if let Some(ref v) = m.video {
        w.put_uvarint(v.track_number);
        w.put_uvarint(v.default_dur_ns);
    }
    for a in &m.audios {
        w.put_uvarint(a.track_number);
        w.put_uvarint(a.default_dur_ns);
    }

    w.put_bytes(&m.raw_header);

    w.put_uvarint(m.cues.len() as u64);
    if !m.cues.is_empty() {
        let mut prev_cue_time = 0i64;
        for c in &m.cues {
            w.put_svarint(c.cue_time - prev_cue_time);
            prev_cue_time = c.cue_time;
        }
        let mut prev_time_ms = 0i64;
        for c in &m.cues {
            w.put_svarint(c.time_ms - prev_time_ms);
            prev_time_ms = c.time_ms;
        }
        let mut prev_off = 0i64;
        for c in &m.cues {
            w.put_svarint(c.cluster_offset - prev_off);
            prev_off = c.cluster_offset;
        }
    }

    Ok(w.buf)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn crc32c_standard_check_vector() {
        // RFC 3720 / iSCSI standard CRC32C("123456789") == 0xE3069283.
        assert_eq!(crc32c(b"123456789"), 0xE306_9283);
        assert_eq!(crc32c_update(crc32c(b"1234"), b"56789"), 0xE306_9283);
    }

    #[test]
    fn zigzag_svarint_matches_go_binary_varint() {
        let mut w = BinWriter::new();
        for &v in &[0i64, -1, 1, -2, 2, -64, 64, -1000, 1000] {
            w.put_svarint(v);
        }
        // Go binary.AppendVarint: 0->0x00, -1->0x01, 1->0x02, -2->0x03, 2->0x04, -64->0x7f, 64->0x80,0x01
        assert_eq!(&w.buf[0..8], &[0x00, 0x01, 0x02, 0x03, 0x04, 0x7f, 0x80, 0x01]);
    }
}
