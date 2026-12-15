use std::io::{self, Read, Write};
use serde::{Deserialize, Serialize};

pub const MAX_FRAME_BYTES: usize = 32 * 1024 * 1024;
pub const SCHEMA_VERSION: u32 = 3;

#[derive(Debug, Clone, Deserialize)]
#[serde(tag = "op", rename_all = "snake_case")]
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
        #[serde(default)]
        commit: bool,
    },
    DeleteItems {
        seq: u64,
        item_ids: Vec<i64>,
        #[serde(default)]
        commit: bool,
    },
    DeleteLibrary {
        seq: u64,
        library_id: i64,
        #[serde(default)]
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
            | Request::DeleteItems { seq, .. }
            | Request::DeleteLibrary { seq, .. }
            | Request::Commit { seq }
            | Request::Search { seq, .. }
            | Request::Shutdown { seq } => *seq,
        }
    }

    pub fn is_write(&self) -> bool {
        matches!(
            self,
            Request::Reset { .. }
                | Request::UpsertBatch { .. }
                | Request::DeleteItems { .. }
                | Request::DeleteLibrary { .. }
                | Request::Commit { .. }
        )
    }
}

/// Lean full-text search + RBAC access document indexed into Tantivy.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SearchDocument {
    pub item_id: i64,
    pub library_id: i64,
    pub kind: String,
    pub title: String,
    #[serde(default)]
    pub original_title: String,
    #[serde(default)]
    pub parental_rating: i16,
    #[serde(default)]
    pub genres: Vec<String>,
    #[serde(default)]
    pub tags: Vec<String>,
    #[serde(default)]
    pub entity_names: Vec<String>,
}

#[derive(Debug, Clone, Default, Deserialize, Serialize)]
pub struct AccessFilter {
    #[serde(default)]
    pub all_libraries: bool,
    #[serde(default)]
    pub allowed_library_ids: Vec<i64>,
    #[serde(default)]
    pub max_parental_rating: Option<i16>,
    #[serde(default)]
    pub blocked_tags: Vec<String>,
}

#[derive(Debug, Clone, Deserialize)]
pub struct SearchRequest {
    pub q: String,
    #[serde(default)]
    pub access: AccessFilter,
    #[serde(default)]
    pub kinds: Vec<String>,
    #[serde(default = "default_search_limit")]
    pub limit: usize,
}

fn default_search_limit() -> usize {
    25
}

#[derive(Debug, Clone, Serialize)]
pub struct Response {
    pub seq: u64,
    pub ok: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub error: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub schema_version: Option<u32>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub doc_count: Option<u64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub segment_count: Option<usize>,
    #[serde(skip_serializing_if = "Option::is_none")]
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
            item_ids: None,
        }
    }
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

pub fn write_frame<W: Write>(w: &mut W, resp: &Response) -> io::Result<()> {
    let payload = serde_json::to_vec(resp)
        .map_err(|e| io::Error::new(io::ErrorKind::InvalidData, e))?;
    if payload.len() > MAX_FRAME_BYTES {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            format!("response frame too large: {}", payload.len()),
        ));
    }
    let len_buf = (payload.len() as u32).to_be_bytes();
    w.write_all(&len_buf)?;
    w.write_all(&payload)?;
    w.flush()
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Cursor;

    #[test]
    fn request_decode_and_lane_classification() {
        let upsert: Request = serde_json::from_str(
            r#"{
                "op": "upsert_batch",
                "seq": 7,
                "commit": true,
                "docs": [{
                    "item_id": 101,
                    "library_id": 2,
                    "kind": "movie",
                    "title": "进击的巨人",
                    "original_title": "進撃の巨人",
                    "parental_rating": 16,
                    "genres": ["action"],
                    "tags": ["anime"],
                    "entity_names": ["Hajime Isayama"]
                }]
            }"#,
        )
        .expect("decode upsert_batch");
        assert_eq!(upsert.seq(), 7);
        assert!(upsert.is_write());

        let search_req: Request = serde_json::from_str(
            r#"{
                "op": "search",
                "seq": 8,
                "query": {
                    "q": "巨人",
                    "access": {
                        "allowed_library_ids": [2],
                        "max_parental_rating": 16,
                        "blocked_tags": ["nsfw"]
                    },
                    "kinds": ["movie"]
                }
            }"#,
        )
        .expect("decode search");
        assert_eq!(search_req.seq(), 8);
        assert!(!search_req.is_write());
        match search_req {
            Request::Search { query, .. } => {
                assert_eq!(query.limit, 25);
                assert_eq!(query.access.max_parental_rating, Some(16));
                assert_eq!(query.access.blocked_tags, vec!["nsfw"]);
            }
            _ => panic!("expected Search"),
        }
    }

    #[test]
    fn response_frame_round_trip_and_length_bounds() {
        let mut resp = Response::ok(42);
        resp.item_ids = Some(vec![10, 20, 30]);

        let mut buf = Vec::new();
        write_frame(&mut buf, &resp).expect("write_frame");

        let mut cur = Cursor::new(buf);
        let payload = read_frame(&mut cur).expect("read_frame").expect("frame");
        let v: serde_json::Value = serde_json::from_slice(&payload).expect("json");
        assert_eq!(v["seq"], 42);
        assert_eq!(v["ok"], true);
        assert_eq!(v["item_ids"], serde_json::json!([10, 20, 30]));
        assert!(v.get("summaries").is_none());
        assert!(v.get("total").is_none());
        assert!(read_frame(&mut cur).expect("eof").is_none());

        let mut zero_len = Cursor::new(0u32.to_be_bytes().to_vec());
        assert!(read_frame(&mut zero_len).is_err());

        let mut oversized = Cursor::new(((MAX_FRAME_BYTES as u32) + 1).to_be_bytes().to_vec());
        assert!(read_frame(&mut oversized).is_err());
    }
}
