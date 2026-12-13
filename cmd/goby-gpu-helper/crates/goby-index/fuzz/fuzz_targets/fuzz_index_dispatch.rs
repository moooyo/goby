#![no_main]

use libfuzzer_sys::fuzz_target;

use goby_index::codec::marshal_multi_audio_index;
use goby_index::{index_multi_audio, SliceReader};

fuzz_target!(|data: &[u8]| {
    if data.is_empty() {
        return;
    }

    // Use the first byte to vary track selection combinations while keeping
    // the remainder as raw container bytes.
    let mode = data[0];
    let payload = &data[1..];
    let reader = SliceReader::new(payload);

    let (video_idx, audio_idxs): (i32, &[i32]) = match mode & 0x03 {
        0 => (0, &[1]),
        1 => (0, &[]),
        2 => (0, &[1, 2]),
        _ => (-1, &[0]),
    };

    if let Ok(idx) = index_multi_audio(&reader, video_idx, audio_idxs) {
        let _ = marshal_multi_audio_index(&idx, i64::from(mode));
    }
});
