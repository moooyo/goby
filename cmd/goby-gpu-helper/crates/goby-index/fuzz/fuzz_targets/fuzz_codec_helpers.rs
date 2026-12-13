#![no_main]

use libfuzzer_sys::fuzz_target;

use goby_index::codec::crc32c;
use goby_index::types::{
    build_dfla_payload, normalize_iso639_lang, opus_head_to_dops, parse_flac_metadata,
    rescale_i64, synthesize_aac_asc, synthesize_dac3_from_frame, synthesize_dec3_from_frame,
};

fuzz_target!(|data: &[u8]| {
    let _ = crc32c(data);
    let _ = opus_head_to_dops(data);
    let _ = build_dfla_payload(data);
    let _ = parse_flac_metadata(data);
    let _ = synthesize_dac3_from_frame(data);
    let _ = synthesize_dec3_from_frame(data);

    if let Ok(s) = std::str::from_utf8(data) {
        let _ = normalize_iso639_lang(s);
    }

    if data.len() >= 12 {
        let aot = i32::from_le_bytes([data[0], data[1], data[2], data[3]]);
        let sr = i32::from_le_bytes([data[4], data[5], data[6], data[7]]);
        let ch = i32::from_le_bytes([data[8], data[9], data[10], data[11]]);
        let _ = synthesize_aac_asc(aot, sr, ch);
    }

    if data.len() >= 24 {
        let val = i64::from_le_bytes(data[0..8].try_into().unwrap());
        let num = i64::from_le_bytes(data[8..16].try_into().unwrap());
        let den = i64::from_le_bytes(data[16..24].try_into().unwrap());
        let _ = rescale_i64(val, num, den);
    }
});
