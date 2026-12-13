pub mod codec;
pub mod mkv;
pub mod mp4;
pub mod types;

use std::collections::HashSet;
use std::fs::File;
use std::io::{self, Read, Write};
use std::os::unix::fs::FileExt;
use std::sync::Arc;

use serde::{Deserialize, Serialize};

use crate::av::CancelState;
use crate::wire::JobResult;

use self::codec::marshal_multi_audio_index;
use self::mkv::index_multi_audio_mkv;
use self::mp4::index_multi_audio_mp4;
use self::types::{IndexError, MultiAudioIndex};

/// Maximum pipe-buffered input size when a non-seekable fd (e.g. MemoryBackend
/// in unit tests) is passed to `build_index`. Regular POSIX files use zero-copy
/// `pread` directly with no buffering cap.
const MAX_PIPE_INDEX_INPUT_BYTES: u64 = 32 << 20;

/// Request payload for `op: "run", kind: "build_index"`.
#[derive(Debug, Clone, Default, Deserialize, PartialEq, Eq)]
#[serde(default)]
pub struct BuildIndexSpec {
    pub job_id: String,
    pub input_url: String,
    pub source_mtime_ns: i64,
    pub video_track_idx: i32,
    pub audio_track_idxs: Vec<i32>,
    pub fallback_auto_audio: bool,
}

/// Structured telemetry emitted in `OutgoingMessage::Done.result` alongside the
/// binary `goby.idx.v2` blob streamed to the `out` fd.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct BuildIndexResult {
    pub container: String,
    pub duration_ms: i64,
    pub video_track_idx: i32,
    pub audio_track_count: usize,
    pub subtitle_track_count: usize,
    pub keyframe_count: usize,
    pub blob_bytes: usize,
}

pub trait IndexReader {
    fn size(&self) -> u64;
    fn read_exact_at(&self, buf: &mut [u8], offset: u64) -> io::Result<()>;
}

struct FileReader {
    file: File,
    size: u64,
}

impl IndexReader for FileReader {
    fn size(&self) -> u64 {
        self.size
    }

    fn read_exact_at(&self, mut buf: &mut [u8], mut offset: u64) -> io::Result<()> {
        while !buf.is_empty() {
            let n = self.file.read_at(buf, offset)?;
            if n == 0 {
                return Err(io::Error::new(io::ErrorKind::UnexpectedEof, "unexpected eof"));
            }
            buf = &mut buf[n..];
            offset += n as u64;
        }
        Ok(())
    }
}

pub struct SliceReader<'a> {
    data: &'a [u8],
}

impl<'a> SliceReader<'a> {
    pub fn new(data: &'a [u8]) -> Self {
        Self { data }
    }
}

impl IndexReader for SliceReader<'_> {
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
        Ok(())
    }
}

pub fn parse_build_index_spec(val: serde_json::Value) -> Result<BuildIndexSpec, serde_json::Error> {
    serde_json::from_value(val)
}

pub fn index_multi_audio(
    r: &dyn IndexReader,
    video_track_idx: i32,
    audio_track_idxs: &[i32],
) -> Result<MultiAudioIndex, IndexError> {
    let size = r.size();
    if size < 16 {
        return Err(IndexError::unsupported("file_too_small"));
    }
    if video_track_idx < 0 && audio_track_idxs.is_empty() {
        return Err(IndexError::unsupported("no_tracks_selected"));
    }

    let mut seen = HashSet::with_capacity(audio_track_idxs.len() + 1);
    if video_track_idx >= 0 {
        seen.insert(video_track_idx);
    }
    for &idx in audio_track_idxs {
        if idx < 0 {
            return Err(IndexError::unsupported("invalid_audio_track_idx"));
        }
        if !seen.insert(idx) {
            return Err(IndexError::unsupported("duplicate_track_idx"));
        }
    }

    let mut head = [0u8; 12];
    r.read_exact_at(&mut head, 0)
        .map_err(|_| IndexError::unsupported("read_header_failed"))?;

    if head[0..4] == [0x1A, 0x45, 0xDF, 0xA3] {
        return index_multi_audio_mkv(r, video_track_idx, audio_track_idxs);
    }
    if matches!(
        &head[4..8],
        b"ftyp" | b"moov" | b"mdat" | b"free" | b"skip" | b"wide" | b"pnot" | b"uuid"
    ) {
        return index_multi_audio_mp4(r, video_track_idx, audio_track_idxs);
    }

    Err(IndexError::unsupported("unsupported_container"))
}

enum InputSource {
    File(FileReader),
    Memory(Vec<u8>),
}

impl InputSource {
    fn as_reader(&self) -> &dyn IndexReader {
        match self {
            Self::File(f) => f,
            Self::Memory(buf) => buf,
        }
    }
}

impl IndexReader for Vec<u8> {
    fn size(&self) -> u64 {
        self.len() as u64
    }

    fn read_exact_at(&self, buf: &mut [u8], offset: u64) -> io::Result<()> {
        SliceReader::new(self.as_slice()).read_exact_at(buf, offset)
    }
}

fn open_input_source(spec: &BuildIndexSpec, in_file: Option<File>) -> Result<InputSource, IndexError> {
    let file = match in_file {
        Some(f) => f,
        None => {
            if spec.input_url.is_empty() {
                return Err(IndexError::io("build_index requires an input fd or input_url"));
            }
            File::open(&spec.input_url)
                .map_err(|e| IndexError::io(format!("open {}: {}", spec.input_url, e)))?
        }
    };

    let meta = file
        .metadata()
        .map_err(|e| IndexError::io(format!("fstat input fd: {}", e)))?;
    if meta.is_file() {
        return Ok(InputSource::File(FileReader {
            file,
            size: meta.len(),
        }));
    }

    // Non-seekable pipe (e.g. unit tests with storage.MemoryBackend).
    let mut buf = Vec::new();
    let mut limited = file.take(MAX_PIPE_INDEX_INPUT_BYTES + 1);
    limited
        .read_to_end(&mut buf)
        .map_err(|e| IndexError::io(format!("read pipe input: {}", e)))?;
    if buf.len() as u64 > MAX_PIPE_INDEX_INPUT_BYTES {
        return Err(IndexError::unsupported("pipe_input_too_large"));
    }
    Ok(InputSource::Memory(buf))
}

/// Executes a `kind: "build_index"` job, writing the serialized binary `goby.idx.v2`
/// blob to `out_file` and returning summary telemetry JSON.
pub fn run_build_index(
    spec: &BuildIndexSpec,
    in_file: Option<File>,
    mut out_file: File,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled(0), None);
    }

    let source = match open_input_source(spec, in_file) {
        Ok(s) => s,
        Err(IndexError::Unsupported(reason)) => {
            return (JobResult::error("unsupported", false, reason), None);
        }
        Err(IndexError::Io(msg)) => {
            return (JobResult::error("input_open_failed", false, msg), None);
        }
    };

    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled(0), None);
    }

    let reader = source.as_reader();
    let idx_res = match index_multi_audio(reader, spec.video_track_idx, &spec.audio_track_idxs) {
        Ok(idx) => Ok(idx),
        Err(e) if spec.fallback_auto_audio && !spec.audio_track_idxs.is_empty() => {
            index_multi_audio(reader, spec.video_track_idx, &[]).map_err(|_| e)
        }
        Err(e) => Err(e),
    };

    let idx = match idx_res {
        Ok(i) => i,
        Err(IndexError::Unsupported(reason)) => {
            return (JobResult::error("unsupported", false, reason), None);
        }
        Err(IndexError::Io(msg)) => {
            return (JobResult::error("index_failed", false, msg), None);
        }
    };

    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled(0), None);
    }

    let blob = match marshal_multi_audio_index(&idx, spec.source_mtime_ns) {
        Ok(b) => b,
        Err(IndexError::Unsupported(reason)) => {
            return (JobResult::error("unsupported", false, reason), None);
        }
        Err(IndexError::Io(msg)) => {
            return (JobResult::error("marshal_failed", false, msg), None);
        }
    };

    if let Err(e) = out_file.write_all(&blob).and_then(|_| out_file.flush()) {
        if cancel.is_canceled_or_shutdown() {
            return (JobResult::canceled(0), None);
        }
        return (
            JobResult::error("output_write_failed", false, format!("write goby.idx.v2: {}", e)),
            None,
        );
    }

    let summary = BuildIndexResult {
        container: idx.container.to_string(),
        duration_ms: idx.duration_ms,
        video_track_idx: idx.video_track_idx,
        audio_track_count: idx.audio_tracks.len(),
        subtitle_track_count: idx.subtitle_tracks.len(),
        keyframe_count: idx.keyframes.len(),
        blob_bytes: blob.len(),
    };

    let result_val = serde_json::to_value(&summary).ok();
    (JobResult::success(idx.keyframes.len() as i64), result_val)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parse_build_index_spec_defaults_and_fields() {
        let empty: BuildIndexSpec = parse_build_index_spec(serde_json::json!({})).unwrap();
        assert_eq!(empty.video_track_idx, 0);
        assert!(empty.audio_track_idxs.is_empty());
        assert!(!empty.fallback_auto_audio);

        let full: BuildIndexSpec = parse_build_index_spec(serde_json::json!({
            "job_id": "idx-42",
            "source_mtime_ns": 1735689600000000000i64,
            "video_track_idx": 0,
            "audio_track_idxs": [1, 2],
            "fallback_auto_audio": true,
        }))
        .unwrap();
        assert_eq!(full.job_id, "idx-42");
        assert_eq!(full.source_mtime_ns, 1735689600000000000);
        assert_eq!(full.video_track_idx, 0);
        assert_eq!(full.audio_track_idxs, vec![1, 2]);
        assert!(full.fallback_auto_audio);
    }

    #[test]
    fn index_multi_audio_rejects_invalid_track_selections() {
        let dummy = SliceReader::new(&[0u8; 32]);
        assert_eq!(
            index_multi_audio(&dummy, -1, &[]).unwrap_err(),
            IndexError::unsupported("no_tracks_selected")
        );
        assert_eq!(
            index_multi_audio(&dummy, 0, &[0]).unwrap_err(),
            IndexError::unsupported("duplicate_track_idx")
        );
        assert_eq!(
            index_multi_audio(&dummy, 0, &[1, 1]).unwrap_err(),
            IndexError::unsupported("duplicate_track_idx")
        );
        assert_eq!(
            index_multi_audio(&dummy, 0, &[-1]).unwrap_err(),
            IndexError::unsupported("invalid_audio_track_idx")
        );
    }
}
