#![no_main]

use libfuzzer_sys::fuzz_target;

use goby_index::codec::marshal_multi_audio_index;
use goby_index::mkv::index_multi_audio_mkv;
use goby_index::SliceReader;

fuzz_target!(|data: &[u8]| {
    let reader = SliceReader::new(data);

    if let Ok(idx) = index_multi_audio_mkv(&reader, 0, &[1]) {
        let _ = marshal_multi_audio_index(&idx, 0);
    }
    if let Ok(idx) = index_multi_audio_mkv(&reader, 0, &[]) {
        let _ = marshal_multi_audio_index(&idx, 1);
    }
});
