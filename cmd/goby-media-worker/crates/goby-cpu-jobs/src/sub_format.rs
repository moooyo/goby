//! Shared subtitle formatting, timestamp conversion, ASS text extraction, and
//! Blu-ray PGS `.sup` framing helpers used by both `extract_subs` and `remux`.

use goby_libav::ffi;

/// Fallback cue display duration when a container packet omits duration.
pub const DEFAULT_CUE_DURATION_MS: i64 = 2_000;

/// Minimal fallback ASS v4+ script header emitted when container extradata is absent.
pub const DEFAULT_ASS_HEADER: &[u8] = b"[Script Info]\nScriptType: v4.00+\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n";

/// Reports whether `id` is a text-based subtitle codec supported for extraction.
pub fn is_text_subtitle_codec_id(id: ffi::AVCodecID) -> bool {
    matches!(
        id,
        ffi::AV_CODEC_ID_ASS
            | ffi::AV_CODEC_ID_SSA
            | ffi::AV_CODEC_ID_WEBVTT
            | ffi::AV_CODEC_ID_SUBRIP
            | ffi::AV_CODEC_ID_SRT
            | ffi::AV_CODEC_ID_TEXT
            | ffi::AV_CODEC_ID_MOV_TEXT
    )
}

/// Strips trailing NUL bytes from a subtitle payload or extradata slice.
pub fn trim_trailing_nuls(data: &[u8]) -> &[u8] {
    let mut end = data.len();
    while end > 0 && data[end - 1] == 0 {
        end -= 1;
    }
    &data[..end]
}

/// Unwraps the 2-byte big-endian length prefix used by `AV_CODEC_ID_MOV_TEXT`
/// packets, returning `raw` unchanged for other codecs or malformed lengths.
pub fn unwrap_mov_text_payload(codec_id: ffi::AVCodecID, raw: &[u8]) -> &[u8] {
    if codec_id == ffi::AV_CODEC_ID_MOV_TEXT && raw.len() >= 2 {
        let text_len = u16::from_be_bytes([raw[0], raw[1]]) as usize;
        if 2 + text_len <= raw.len() {
            return &raw[2..2 + text_len];
        }
    }
    raw
}

/// Formats milliseconds as SRT timestamp `HH:MM:SS,mmm`.
pub fn format_srt_timestamp(ms: i64) -> String {
    let clamped = ms.max(0) as u64;
    let hours = clamped / 3_600_000;
    let mins = (clamped % 3_600_000) / 60_000;
    let secs = (clamped % 60_000) / 1_000;
    let millis = clamped % 1_000;
    format!("{:02}:{:02}:{:02},{:03}", hours, mins, secs, millis)
}

/// Formats milliseconds as WebVTT timestamp `HH:MM:SS.mmm`.
pub fn format_vtt_timestamp(ms: i64) -> String {
    let clamped = ms.max(0) as u64;
    let hours = clamped / 3_600_000;
    let mins = (clamped % 3_600_000) / 60_000;
    let secs = (clamped % 60_000) / 1_000;
    let millis = clamped % 1_000;
    format!("{:02}:{:02}:{:02}.{:03}", hours, mins, secs, millis)
}

/// Formats milliseconds as ASS/SSA timestamp `H:MM:SS.cc` (centiseconds).
pub fn format_ass_timestamp(ms: i64) -> String {
    let clamped = ms.max(0) as u64;
    let cs_total = clamped / 10;
    let hours = cs_total / 360_000;
    let mins = (cs_total % 360_000) / 6_000;
    let secs = (cs_total % 6_000) / 100;
    let cs = cs_total % 100;
    format!("{}:{:02}:{:02}.{:02}", hours, mins, secs, cs)
}

/// Formats one subtitle packet into a complete ASS `Dialogue:` line ending with `\n`.
/// When `src_is_ass` is `true`, packets already beginning with `Dialogue:` or `Comment:`
/// are passed through, and Matroska-style `ReadOrder,Layer,Style,...` packets are
/// converted into standard ASS `Dialogue: Layer,Start,End,Style,...`.
/// When `src_is_ass` is `false` (SRT/WebVTT/MOV_TEXT/plain text), commas and leading
/// prefixes are treated literally as dialogue text.
pub fn format_ass_dialogue_line(
    packet_text: &str,
    start_ms: i64,
    end_ms: i64,
    src_is_ass: bool,
) -> String {
    let trimmed = packet_text.trim_matches(|c| c == '\r' || c == '\n');
    if src_is_ass {
        let lower_prefix = trimmed.get(..9).unwrap_or("");
        if lower_prefix.eq_ignore_ascii_case("dialogue:")
            || trimmed
                .get(..8)
                .map(|p| p.eq_ignore_ascii_case("comment:"))
                .unwrap_or(false)
        {
            return format!("{}\n", trimmed);
        }
    }

    let start = format_ass_timestamp(start_ms);
    let end = format_ass_timestamp(end_ms);

    // Matroska ASS packet layout: ReadOrder,Layer,Style,Name,MarginL,MarginR,MarginV,Effect,Text
    if src_is_ass {
        if let Some((_read_order, after_order)) = trimmed.split_once(',') {
            if let Some((layer, rest)) = after_order.split_once(',') {
                return format!(
                    "Dialogue: {},{},{},{}\n",
                    layer.trim(),
                    start,
                    end,
                    rest
                );
            }
        }
    }

    let escaped = trimmed.replace("\r\n", "\\N").replace('\n', "\\N");
    format!(
        "Dialogue: 0,{},{},Default,,0,0,0,,{}\n",
        start, end, escaped
    )
}

/// Extracts plain UTF-8 dialogue text from a Matroska/ASS packet, stripping
/// ASS override tag blocks `{...}` and converting `\N`/`\n` into newlines.
pub fn ass_packet_to_plain_text(raw: &str) -> String {
    let mut text = raw.trim_matches(|c| c == '\r' || c == '\n');
    if text
        .get(..9)
        .map(|p| p.eq_ignore_ascii_case("dialogue:"))
        .unwrap_or(false)
    {
        // Standard ASS Dialogue line has 9 commas before Text.
        let mut commas = 0usize;
        for (idx, ch) in text.char_indices() {
            if ch == ',' {
                commas += 1;
                if commas == 9 {
                    text = &text[idx + 1..];
                    break;
                }
            }
        }
    } else {
        // Matroska ASS packet has 8 commas before Text (ReadOrder..Effect).
        let mut commas = 0usize;
        for (idx, ch) in text.char_indices() {
            if ch == ',' {
                commas += 1;
                if commas == 8 {
                    text = &text[idx + 1..];
                    break;
                }
            }
        }
    }

    let mut out = String::with_capacity(text.len());
    let mut chars = text.chars().peekable();
    let mut in_brace = false;
    while let Some(ch) = chars.next() {
        if ch == '{' {
            in_brace = true;
            continue;
        }
        if ch == '}' {
            in_brace = false;
            continue;
        }
        if in_brace {
            continue;
        }
        if ch == '\\' {
            match chars.peek().copied() {
                Some('N') | Some('n') => {
                    chars.next();
                    out.push('\n');
                    continue;
                }
                Some('h') => {
                    chars.next();
                    out.push(' ');
                    continue;
                }
                _ => {}
            }
        }
        out.push(ch);
    }
    out.trim().to_string()
}

/// Reports whether `raw` already begins with a valid Blu-ray `.sup` `"PG"` segment.
pub fn is_already_sup_framed(raw: &[u8]) -> bool {
    if raw.len() < 13 || &raw[0..2] != b"PG" {
        return false;
    }
    let seg_len = u16::from_be_bytes([raw[11], raw[12]]) as usize;
    13 + seg_len <= raw.len()
}

/// Frames a raw container PGS packet (MKV/M2TS/MP4) into standard Blu-ray `.sup`
/// segments: `"PG"` (2B) + PTS 90kHz (4B BE) + DTS 90kHz (4B BE) +
/// `[1B type][2B BE len][payload]`. Packets that are already `.sup`-framed are
/// appended verbatim.
pub fn append_pgs_sup_segments(out: &mut Vec<u8>, raw: &[u8], pts_90k: u32, dts_90k: u32) {
    if is_already_sup_framed(raw) {
        out.extend_from_slice(raw);
        return;
    }
    let mut seg_hdr = [0u8; 10];
    seg_hdr[0] = b'P';
    seg_hdr[1] = b'G';
    seg_hdr[2..6].copy_from_slice(&pts_90k.to_be_bytes());
    seg_hdr[6..10].copy_from_slice(&dts_90k.to_be_bytes());
    let mut pos = 0usize;
    while pos + 3 <= raw.len() {
        let seg_len = u16::from_be_bytes([raw[pos + 1], raw[pos + 2]]) as usize;
        let end = pos + 3 + seg_len;
        if end > raw.len() {
            break;
        }
        out.extend_from_slice(&seg_hdr);
        out.extend_from_slice(&raw[pos..end]);
        pos = end;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn unwrap_mov_text_handles_prefixed_and_plain_payloads() {
        let mov = [0x00u8, 0x05, b'H', b'e', b'l', b'l', b'o', 0x00, 0x00];
        assert_eq!(
            unwrap_mov_text_payload(ffi::AV_CODEC_ID_MOV_TEXT, &mov),
            b"Hello"
        );
        assert_eq!(
            unwrap_mov_text_payload(ffi::AV_CODEC_ID_SUBRIP, &mov),
            &mov[..]
        );
        let short = [0x00u8, 0x99, b'A'];
        assert_eq!(
            unwrap_mov_text_payload(ffi::AV_CODEC_ID_MOV_TEXT, &short),
            &short[..]
        );
    }

    #[test]
    fn ass_plain_text_handles_dialogue_and_matroska_packets() {
        let mkv_pkt = "12,0,Default,,0,0,0,,{\\an8\\i1}Hello\\N{\\r}World\\h!";
        assert_eq!(ass_packet_to_plain_text(mkv_pkt), "Hello\nWorld !");

        let dlg_pkt = "Dialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,{\\b1}Line1\\nLine2";
        assert_eq!(ass_packet_to_plain_text(dlg_pkt), "Line1\nLine2");
    }

    #[test]
    fn ass_dialogue_fallback_escapes_multiline_text() {
        assert_eq!(
            format_ass_dialogue_line("Line A\r\nLine B", 1000, 2500, false),
            "Dialogue: 0,0:00:01.00,0:00:02.50,Default,,0,0,0,,Line A\\NLine B\n"
        );
        // Non-ASS (SRT/VTT) text containing commas must NEVER be split as Matroska ReadOrder,Layer,...
        assert_eq!(
            format_ass_dialogue_line("Well, hello, world!", 1000, 2000, false),
            "Dialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,Well, hello, world!\n"
        );
        assert_eq!(
            format_ass_dialogue_line("Dialogue: quoted text", 1000, 2000, false),
            "Dialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,Dialogue: quoted text\n"
        );
    }
}
