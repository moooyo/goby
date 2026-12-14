use std::io::{self, Read, Write};
use serde::{Deserialize, Serialize};

pub const MAX_FRAME_BYTES: usize = 32 * 1024 * 1024;
pub const SCHEMA_VERSION: u32 = 2;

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
    QueryGrid {
        seq: u64,
        query: GridRequest,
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
            | Request::QueryGrid { seq, .. }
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

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SearchDocument {
    pub item_id: i64,
    pub library_id: i64,
    pub kind: String,
    pub title: String,
    #[serde(default)]
    pub sort_title: String,
    #[serde(default)]
    pub original_title: String,
    #[serde(default)]
    pub release_year: i16,
    #[serde(default)]
    pub premiere_date: String,
    #[serde(default)]
    pub premiere_day: Option<i64>,
    #[serde(default)]
    pub added_at_ms: i64,
    #[serde(default)]
    pub community_rating: f32,
    #[serde(default)]
    pub parental_rating: i16,
    #[serde(default)]
    pub poster_blob_key: String,
    #[serde(default)]
    pub backdrop_blob_key: String,
    #[serde(default)]
    pub duration_ms: i64,
    #[serde(default)]
    pub series_id: i64,
    #[serde(default)]
    pub parent_id: i64,
    #[serde(default)]
    pub group_num: i32,
    #[serde(default)]
    pub item_num: i32,
    #[serde(default)]
    pub genres: Vec<String>,
    #[serde(default)]
    pub tags: Vec<String>,
    #[serde(default)]
    pub entity_ids: Vec<i64>,
    #[serde(default)]
    pub entity_names: Vec<String>,
    #[serde(default)]
    pub video_codecs: Vec<String>,
    #[serde(default)]
    pub max_height: i32,
}

/// Static ItemSummary projection stored directly inside Tantivy so search and
/// grid queries require ZERO PostgreSQL static-table JOINs.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct StoredSummary {
    pub id: i64,
    pub library_id: i64,
    pub kind: String,
    pub title: String,
    pub sort_title: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub original_title: String,
    #[serde(default, skip_serializing_if = "is_zero_i16")]
    pub release_year: i16,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub premiere_date: String,
    #[serde(default, skip_serializing_if = "is_zero_i16")]
    pub parental_rating: i16,
    #[serde(default, skip_serializing_if = "is_zero_f32")]
    pub community_rating: f32,
    #[serde(default)]
    pub added_at_unix: i64,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub poster_blob_key: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub backdrop_blob_key: String,
    #[serde(default, skip_serializing_if = "is_zero_i64")]
    pub duration_ms: i64,
    #[serde(default, skip_serializing_if = "is_zero_i64")]
    pub series_id: i64,
    #[serde(default, skip_serializing_if = "is_zero_i64")]
    pub parent_id: i64,
    #[serde(default, skip_serializing_if = "is_zero_i32")]
    pub group_num: i32,
    #[serde(default, skip_serializing_if = "is_zero_i32")]
    pub item_num: i32,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub tags: Vec<String>,
}

fn is_zero_i16(v: &i16) -> bool {
    *v == 0
}
fn is_zero_i32(v: &i32) -> bool {
    *v == 0
}
fn is_zero_i64(v: &i64) -> bool {
    *v == 0
}
fn is_zero_f32(v: &f32) -> bool {
    *v == 0.0
}

impl From<&SearchDocument> for StoredSummary {
    fn from(d: &SearchDocument) -> Self {
        let clamped_rating = if d.community_rating.is_finite() && d.community_rating >= 0.0 {
            d.community_rating
        } else {
            0.0
        };
        Self {
            id: d.item_id,
            library_id: d.library_id,
            kind: d.kind.clone(),
            title: d.title.clone(),
            sort_title: d.sort_title.clone(),
            original_title: d.original_title.clone(),
            release_year: d.release_year,
            premiere_date: d.premiere_date.clone(),
            parental_rating: d.parental_rating,
            community_rating: clamped_rating,
            added_at_unix: d.added_at_ms,
            poster_blob_key: d.poster_blob_key.clone(),
            backdrop_blob_key: d.backdrop_blob_key.clone(),
            duration_ms: d.duration_ms,
            series_id: d.series_id,
            parent_id: d.parent_id,
            group_num: d.group_num,
            item_num: d.item_num,
            tags: d.tags.clone(),
        }
    }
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

#[derive(Debug, Clone, Deserialize, Serialize)]
pub struct GridRequest {
    #[serde(default)]
    pub access: AccessFilter,
    #[serde(default)]
    pub library_ids: Vec<i64>,
    #[serde(default)]
    pub kinds: Vec<String>,
    #[serde(default)]
    pub genres: Vec<String>,
    #[serde(default)]
    pub tags: Vec<String>,
    #[serde(default)]
    pub entity_id: i64,
    #[serde(default)]
    pub year_min: Option<i16>,
    #[serde(default)]
    pub year_max: Option<i16>,
    #[serde(default)]
    pub years: Vec<i16>,
    #[serde(default)]
    pub name_starts_with: String,
    #[serde(default)]
    pub codec: String,
    #[serde(default)]
    pub min_height: i32,
    #[serde(default)]
    pub max_height: i32,
    #[serde(default)]
    pub include_ids: Option<Vec<i64>>,
    #[serde(default)]
    pub exclude_ids: Vec<i64>,
    #[serde(default)]
    pub sort_by: String,
    #[serde(default)]
    pub desc: bool,
    #[serde(default)]
    pub offset: usize,
    #[serde(default = "default_grid_limit")]
    pub limit: usize,
}

fn default_grid_limit() -> usize {
    50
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
    #[serde(skip_serializing_if = "Option::is_none")]
    pub summaries: Option<Vec<StoredSummary>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub total: Option<usize>,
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
            summaries: None,
            total: None,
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
            summaries: None,
            total: None,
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
