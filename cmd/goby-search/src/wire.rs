use std::io::{self, Read, Write};

pub const MAX_FRAME_BYTES: usize = 32 * 1024 * 1024;
pub const SCHEMA_VERSION: u32 = 6;

const OP_HELLO: u8 = 1;
const OP_PING: u8 = 2;
const OP_STATS: u8 = 3;
const OP_RESET: u8 = 4;
const OP_UPSERT_BATCH: u8 = 5;
const OP_DELETE_ITEMS: u8 = 6;
const OP_DELETE_LIBRARY: u8 = 7;
const OP_COMMIT: u8 = 8;
const OP_SEARCH: u8 = 9;
const OP_SHUTDOWN: u8 = 10;
const OP_INSERT_BATCH: u8 = 11;
const OP_SET_WATERMARK: u8 = 12;

const RESP_FLAG_ERROR: u8 = 1 << 0;
const RESP_FLAG_STATS: u8 = 1 << 1;
const RESP_FLAG_ITEM_IDS: u8 = 1 << 2;

const DEFAULT_SEARCH_LIMIT: usize = 25;

#[derive(Debug, Clone)]
pub enum Request {
    Hello {
        seq: u64,
    },
    Ping {
        seq: u64,
    },
    Stats {
        seq: u64,
    },
    Reset {
        seq: u64,
    },
    UpsertBatch {
        seq: u64,
        docs: Vec<SearchDocument>,
        commit: bool,
    },
    InsertBatch {
        seq: u64,
        docs: Vec<SearchDocument>,
        commit: bool,
    },
    SetWatermark {
        seq: u64,
        last_indexed_at_ms: i64,
        ready: bool,
        commit: bool,
    },
    DeleteItems {
        seq: u64,
        item_ids: Vec<i64>,
        commit: bool,
    },
    DeleteLibrary {
        seq: u64,
        library_id: i64,
        commit: bool,
    },
    Commit {
        seq: u64,
    },
    Search {
        seq: u64,
        query: SearchRequest,
    },
    Shutdown {
        seq: u64,
    },
}

impl Request {
    pub fn seq(&self) -> u64 {
        match self {
            Request::Hello { seq }
            | Request::Ping { seq }
            | Request::Stats { seq }
            | Request::Reset { seq }
            | Request::UpsertBatch { seq, .. }
            | Request::InsertBatch { seq, .. }
            | Request::SetWatermark { seq, .. }
            | Request::DeleteItems { seq, .. }
            | Request::DeleteLibrary { seq, .. }
            | Request::Commit { seq, .. }
            | Request::Search { seq, .. }
            | Request::Shutdown { seq } => *seq,
        }
    }

    pub fn is_write(&self) -> bool {
        matches!(
            self,
            Request::Reset { .. }
                | Request::UpsertBatch { .. }
                | Request::InsertBatch { .. }
                | Request::SetWatermark { .. }
                | Request::DeleteItems { .. }
                | Request::DeleteLibrary { .. }
                | Request::Commit { .. }
        )
    }
}

/// Lean full-text search + RBAC access document indexed into Tantivy.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SearchDocument {
    pub item_id: i64,
    pub library_id: i64,
    pub kind: String,
    pub title: String,
    pub original_title: String,
    pub parental_rating: i16,
    pub genres: Vec<String>,
    pub tags: Vec<String>,
    pub entity_names: Vec<String>,
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct AccessFilter {
    pub all_libraries: bool,
    pub allowed_library_ids: Vec<i64>,
    pub max_parental_rating: Option<i16>,
    pub blocked_tags: Vec<String>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SearchRequest {
    pub q: String,
    pub access: AccessFilter,
    pub kinds: Vec<String>,
    pub limit: usize,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Response {
    pub seq: u64,
    pub ok: bool,
    pub error: Option<String>,
    pub schema_version: Option<u32>,
    pub doc_count: Option<u64>,
    pub segment_count: Option<usize>,
    pub last_indexed_at_ms: Option<i64>,
    pub ready: Option<bool>,
    pub item_ids: Option<Vec<i64>>,
}

impl Response {
    pub fn ok(seq: u64) -> Self {
        Self {
            seq,
            ok: true,
            error: None,
            schema_version: None,
            doc_count: None,
            segment_count: None,
            last_indexed_at_ms: None,
            ready: None,
            item_ids: None,
        }
    }

    pub fn err(seq: u64, msg: impl Into<String>) -> Self {
        Self {
            seq,
            ok: false,
            error: Some(msg.into()),
            schema_version: None,
            doc_count: None,
            segment_count: None,
            last_indexed_at_ms: None,
            ready: None,
            item_ids: None,
        }
    }
}

struct CursorReader<'a> {
    buf: &'a [u8],
    pos: usize,
}

impl<'a> CursorReader<'a> {
    fn new(buf: &'a [u8]) -> Self {
        Self { buf, pos: 0 }
    }

    fn remaining(&self) -> usize {
        self.buf.len().saturating_sub(self.pos)
    }

    fn take(&mut self, n: usize) -> io::Result<&'a [u8]> {
        if self.remaining() < n {
            return Err(io::Error::new(
                io::ErrorKind::UnexpectedEof,
                "truncated binary frame",
            ));
        }
        let slice = &self.buf[self.pos..self.pos + n];
        self.pos += n;
        Ok(slice)
    }

    fn read_u8(&mut self) -> io::Result<u8> {
        Ok(self.take(1)?[0])
    }

    fn read_bool(&mut self) -> io::Result<bool> {
        match self.read_u8()? {
            0 => Ok(false),
            1 => Ok(true),
            v => Err(io::Error::new(
                io::ErrorKind::InvalidData,
                format!("invalid bool byte {v}"),
            )),
        }
    }

    fn read_i16(&mut self) -> io::Result<i16> {
        let b = self.take(2)?;
        Ok(i16::from_le_bytes([b[0], b[1]]))
    }

    fn read_u32(&mut self) -> io::Result<u32> {
        let b = self.take(4)?;
        Ok(u32::from_le_bytes([b[0], b[1], b[2], b[3]]))
    }

    fn read_u64(&mut self) -> io::Result<u64> {
        let b = self.take(8)?;
        Ok(u64::from_le_bytes([
            b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7],
        ]))
    }

    fn read_i64(&mut self) -> io::Result<i64> {
        let b = self.take(8)?;
        Ok(i64::from_le_bytes([
            b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7],
        ]))
    }

    fn read_str(&mut self) -> io::Result<String> {
        let len = self.read_u32()? as usize;
        let bytes = self.take(len)?;
        std::str::from_utf8(bytes)
            .map(|s| s.to_owned())
            .map_err(|e| io::Error::new(io::ErrorKind::InvalidData, e))
    }

    fn read_str_vec(&mut self) -> io::Result<Vec<String>> {
        let count = self.read_u32()? as usize;
        if count > self.remaining() / 4 {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                format!("string vec count {count} exceeds frame bounds"),
            ));
        }
        let mut out = Vec::with_capacity(count);
        for _ in 0..count {
            out.push(self.read_str()?);
        }
        Ok(out)
    }

    fn read_i64_vec(&mut self) -> io::Result<Vec<i64>> {
        let count = self.read_u32()? as usize;
        if count > self.remaining() / 8 {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                format!("i64 vec count {count} exceeds frame bounds"),
            ));
        }
        let mut out = Vec::with_capacity(count);
        for _ in 0..count {
            out.push(self.read_i64()?);
        }
        Ok(out)
    }

    fn ensure_eof(&self) -> io::Result<()> {
        if self.remaining() != 0 {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                format!("{} trailing bytes in binary frame", self.remaining()),
            ));
        }
        Ok(())
    }
}

fn decode_docs(r: &mut CursorReader<'_>) -> io::Result<Vec<SearchDocument>> {
    let count = r.read_u32()? as usize;
    // Each doc has at least 42 bytes of fixed headers/length prefixes.
    if count > r.remaining() / 18 {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            format!("doc count {count} exceeds frame bounds"),
        ));
    }
    let mut docs = Vec::with_capacity(count);
    for _ in 0..count {
        let item_id = r.read_i64()?;
        let library_id = r.read_i64()?;
        let parental_rating = r.read_i16()?;
        let kind = r.read_str()?;
        let title = r.read_str()?;
        let original_title = r.read_str()?;
        let genres = r.read_str_vec()?;
        let tags = r.read_str_vec()?;
        let entity_names = r.read_str_vec()?;
        docs.push(SearchDocument {
            item_id,
            library_id,
            kind,
            title,
            original_title,
            parental_rating,
            genres,
            tags,
            entity_names,
        });
    }
    Ok(docs)
}

pub fn decode_request(frame: &[u8]) -> io::Result<Request> {
    let mut r = CursorReader::new(frame);
    let op = r.read_u8()?;
    let seq = r.read_u64()?;
    let req = match op {
        OP_HELLO => Request::Hello { seq },
        OP_PING => Request::Ping { seq },
        OP_STATS => Request::Stats { seq },
        OP_RESET => Request::Reset { seq },
        OP_UPSERT_BATCH => {
            let commit = r.read_bool()?;
            let docs = decode_docs(&mut r)?;
            Request::UpsertBatch { seq, docs, commit }
        }
        OP_INSERT_BATCH => {
            let commit = r.read_bool()?;
            let docs = decode_docs(&mut r)?;
            Request::InsertBatch { seq, docs, commit }
        }
        OP_SET_WATERMARK => {
            let last_indexed_at_ms = r.read_i64()?;
            let ready = r.read_bool()?;
            let commit = r.read_bool()?;
            Request::SetWatermark {
                seq,
                last_indexed_at_ms,
                ready,
                commit,
            }
        }
        OP_DELETE_ITEMS => {
            let commit = r.read_bool()?;
            let item_ids = r.read_i64_vec()?;
            Request::DeleteItems {
                seq,
                item_ids,
                commit,
            }
        }
        OP_DELETE_LIBRARY => {
            let commit = r.read_bool()?;
            let library_id = r.read_i64()?;
            Request::DeleteLibrary {
                seq,
                library_id,
                commit,
            }
        }
        OP_COMMIT => Request::Commit { seq },
        OP_SEARCH => {
            let q = r.read_str()?;
            let all_libraries = r.read_bool()?;
            let has_max_rating = r.read_bool()?;
            let max_parental_rating = if has_max_rating {
                Some(r.read_i16()?)
            } else {
                None
            };
            let allowed_library_ids = r.read_i64_vec()?;
            let blocked_tags = r.read_str_vec()?;
            let kinds = r.read_str_vec()?;
            let raw_limit = r.read_u32()? as usize;
            let limit = if raw_limit == 0 {
                DEFAULT_SEARCH_LIMIT
            } else {
                raw_limit
            };
            Request::Search {
                seq,
                query: SearchRequest {
                    q,
                    access: AccessFilter {
                        all_libraries,
                        allowed_library_ids,
                        max_parental_rating,
                        blocked_tags,
                    },
                    kinds,
                    limit,
                },
            }
        }
        OP_SHUTDOWN => Request::Shutdown { seq },
        _ => {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                format!("unknown op code {op}"),
            ));
        }
    };
    r.ensure_eof()?;
    Ok(req)
}

pub fn encode_response(resp: &Response, out: &mut Vec<u8>) -> io::Result<()> {
    out.clear();
    let mut flags: u8 = 0;
    if resp.error.is_some() {
        flags |= RESP_FLAG_ERROR;
    }
    if resp.schema_version.is_some()
        || resp.doc_count.is_some()
        || resp.segment_count.is_some()
        || resp.last_indexed_at_ms.is_some()
        || resp.ready.is_some()
    {
        flags |= RESP_FLAG_STATS;
    }
    if resp.item_ids.is_some() {
        flags |= RESP_FLAG_ITEM_IDS;
    }

    out.extend_from_slice(&resp.seq.to_le_bytes());
    out.push(if resp.ok { 1 } else { 0 });
    out.push(flags);

    if let Some(ref err) = resp.error {
        let bytes = err.as_bytes();
        out.extend_from_slice(&(bytes.len() as u32).to_le_bytes());
        out.extend_from_slice(bytes);
    }
    if flags & RESP_FLAG_STATS != 0 {
        out.extend_from_slice(&resp.schema_version.unwrap_or(0).to_le_bytes());
        out.extend_from_slice(&resp.doc_count.unwrap_or(0).to_le_bytes());
        out.extend_from_slice(&(resp.segment_count.unwrap_or(0) as u32).to_le_bytes());
        out.extend_from_slice(&resp.last_indexed_at_ms.unwrap_or(0).to_le_bytes());
        out.push(if resp.ready.unwrap_or(false) { 1 } else { 0 });
    }
    if let Some(ref ids) = resp.item_ids {
        out.extend_from_slice(&(ids.len() as u32).to_le_bytes());
        for &id in ids {
            out.extend_from_slice(&id.to_le_bytes());
        }
    }
    if out.len() > MAX_FRAME_BYTES {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            format!("response frame too large: {}", out.len()),
        ));
    }
    Ok(())
}

pub fn read_frame<R: Read>(r: &mut R) -> io::Result<Option<Vec<u8>>> {
    let mut len_buf = [0u8; 4];
    match r.read_exact(&mut len_buf) {
        Ok(()) => {}
        Err(e) if e.kind() == io::ErrorKind::UnexpectedEof => return Ok(None),
        Err(e) => return Err(e),
    }
    let len = u32::from_be_bytes(len_buf) as usize;
    if len == 0 || len > MAX_FRAME_BYTES {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            format!("invalid frame length {len}"),
        ));
    }
    let mut payload = vec![0u8; len];
    r.read_exact(&mut payload)?;
    Ok(Some(payload))
}

pub fn write_frame_buf<W: Write>(
    w: &mut W,
    resp: &Response,
    scratch: &mut Vec<u8>,
) -> io::Result<()> {
    encode_response(resp, scratch)?;
    let len_buf = (scratch.len() as u32).to_be_bytes();
    w.write_all(&len_buf)?;
    w.write_all(scratch)?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Cursor;

    fn put_str(buf: &mut Vec<u8>, s: &str) {
        buf.extend_from_slice(&(s.len() as u32).to_le_bytes());
        buf.extend_from_slice(s.as_bytes());
    }

    fn put_str_vec(buf: &mut Vec<u8>, vals: &[&str]) {
        buf.extend_from_slice(&(vals.len() as u32).to_le_bytes());
        for s in vals {
            put_str(buf, s);
        }
    }

    #[test]
    fn binary_request_decode_and_lane_classification() {
        let mut upsert_buf = Vec::new();
        upsert_buf.push(OP_UPSERT_BATCH);
        upsert_buf.extend_from_slice(&7u64.to_le_bytes());
        upsert_buf.push(1); // commit=true
        upsert_buf.extend_from_slice(&1u32.to_le_bytes()); // 1 doc
        upsert_buf.extend_from_slice(&101i64.to_le_bytes());
        upsert_buf.extend_from_slice(&2i64.to_le_bytes());
        upsert_buf.extend_from_slice(&16i16.to_le_bytes());
        put_str(&mut upsert_buf, "movie");
        put_str(&mut upsert_buf, "进击的巨人");
        put_str(&mut upsert_buf, "進撃の巨人");
        put_str_vec(&mut upsert_buf, &["action"]);
        put_str_vec(&mut upsert_buf, &["anime"]);
        put_str_vec(&mut upsert_buf, &["Hajime Isayama"]);

        let upsert = decode_request(&upsert_buf).expect("decode upsert_batch");
        assert_eq!(upsert.seq(), 7);
        assert!(upsert.is_write());
        match upsert {
            Request::UpsertBatch { docs, commit, .. } => {
                assert!(commit);
                assert_eq!(docs.len(), 1);
                assert_eq!(docs[0].item_id, 101);
                assert_eq!(docs[0].title, "进击的巨人");
                assert_eq!(docs[0].entity_names, vec!["Hajime Isayama"]);
            }
            _ => panic!("expected UpsertBatch"),
        }

        let mut search_buf = Vec::new();
        search_buf.push(OP_SEARCH);
        search_buf.extend_from_slice(&8u64.to_le_bytes());
        put_str(&mut search_buf, "巨人");
        search_buf.push(0); // all_libraries=false
        search_buf.push(1); // has_max_rating=true
        search_buf.extend_from_slice(&16i16.to_le_bytes());
        search_buf.extend_from_slice(&1u32.to_le_bytes());
        search_buf.extend_from_slice(&2i64.to_le_bytes());
        put_str_vec(&mut search_buf, &["nsfw"]);
        put_str_vec(&mut search_buf, &["movie"]);
        search_buf.extend_from_slice(&0u32.to_le_bytes()); // default limit 25

        let search_req = decode_request(&search_buf).expect("decode search");
        assert_eq!(search_req.seq(), 8);
        assert!(!search_req.is_write());
        match search_req {
            Request::Search { query, .. } => {
                assert_eq!(query.q, "巨人");
                assert_eq!(query.limit, 25);
                assert_eq!(query.access.allowed_library_ids, vec![2]);
                assert_eq!(query.access.max_parental_rating, Some(16));
                assert_eq!(query.access.blocked_tags, vec!["nsfw"]);
                assert_eq!(query.kinds, vec!["movie"]);
            }
            _ => panic!("expected Search"),
        }
        // Verify InsertBatch and SetWatermark decoding and write-lane classification.
        let mut insert_buf = upsert_buf.clone();
        insert_buf[0] = OP_INSERT_BATCH;
        let insert = decode_request(&insert_buf).expect("decode insert_batch");
        assert!(insert.is_write());
        match insert {
            Request::InsertBatch { docs, commit, .. } => {
                assert!(commit);
                assert_eq!(docs.len(), 1);
                assert_eq!(docs[0].item_id, 101);
            }
            _ => panic!("expected InsertBatch"),
        }

        let mut wm_buf = Vec::new();
        wm_buf.push(OP_SET_WATERMARK);
        wm_buf.extend_from_slice(&9u64.to_le_bytes());
        wm_buf.extend_from_slice(&1_700_000_000_123i64.to_le_bytes());
        wm_buf.push(1); // ready=true
        wm_buf.push(1); // commit=true
        let wm_req = decode_request(&wm_buf).expect("decode set_watermark");
        assert_eq!(wm_req.seq(), 9);
        assert!(wm_req.is_write());
        match wm_req {
            Request::SetWatermark {
                last_indexed_at_ms,
                ready,
                commit,
                ..
            } => {
                assert_eq!(last_indexed_at_ms, 1_700_000_000_123);
                assert!(ready);
                assert!(commit);
            }
            _ => panic!("expected SetWatermark"),
        }
    }

    #[test]
    fn binary_response_frame_round_trip_and_length_bounds() {
        let mut resp = Response::ok(42);
        resp.schema_version = Some(SCHEMA_VERSION);
        resp.doc_count = Some(123);
        resp.segment_count = Some(4);
        resp.last_indexed_at_ms = Some(1_700_000_000_555);
        resp.ready = Some(true);
        resp.item_ids = Some(vec![10, 20, 30]);

        let mut buf = Vec::new();
        let mut scratch = Vec::new();
        write_frame_buf(&mut buf, &resp, &mut scratch).expect("write_frame_buf");

        let mut cur = Cursor::new(buf);
        let payload = read_frame(&mut cur).expect("read_frame").expect("frame");
        let mut r = CursorReader::new(&payload);
        assert_eq!(r.read_u64().unwrap(), 42);
        assert!(r.read_bool().unwrap());
        assert_eq!(r.read_u8().unwrap(), RESP_FLAG_STATS | RESP_FLAG_ITEM_IDS);
        assert_eq!(r.read_u32().unwrap(), SCHEMA_VERSION);
        assert_eq!(r.read_u64().unwrap(), 123);
        assert_eq!(r.read_u32().unwrap(), 4);
        assert_eq!(r.read_i64().unwrap(), 1_700_000_000_555);
        assert!(r.read_bool().unwrap());
        assert_eq!(r.read_i64_vec().unwrap(), vec![10, 20, 30]);
        r.ensure_eof().unwrap();
        assert!(read_frame(&mut cur).expect("eof").is_none());

        let mut zero_len = Cursor::new(0u32.to_be_bytes().to_vec());
        assert!(read_frame(&mut zero_len).is_err());

        let mut oversized = Cursor::new(((MAX_FRAME_BYTES as u32) + 1).to_be_bytes().to_vec());
        assert!(read_frame(&mut oversized).is_err());
    }
}
