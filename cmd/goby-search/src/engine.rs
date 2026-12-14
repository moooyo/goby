use std::cmp::Ordering;
use std::collections::{BinaryHeap, HashSet};
use std::fs;
use std::io;
use std::ops::Bound;
use std::path::Path;
use std::sync::Arc;

use tantivy::collector::{Collector, SegmentCollector, TopDocs};
use tantivy::directory::MmapDirectory;
use tantivy::query::{
    AllQuery, BooleanQuery, BoostQuery, Occur, Query, RangeQuery, TermQuery, TermSetQuery,
};
use tantivy::schema::{
    BytesOptions, Field, IndexRecordOption, NumericOptions, Schema, TextFieldIndexing, TextOptions,
    Value, FAST, INDEXED, STORED, STRING,
};
use tantivy::{
    DocAddress, DocId, Index, IndexReader, IndexWriter, ReloadPolicy, Score, Searcher,
    SegmentReader, TantivyDocument, Term,
};

use crate::tokenizer::{
    extract_cjk_bigrams, extract_fold_tokens, fold_text, CjkBigramTokenizer, EdgePrefixTokenizer,
    FoldTokenizer, TOKENIZER_CJK_BIGRAM, TOKENIZER_EDGE_PREFIX, TOKENIZER_FOLD,
};
use crate::wire::{AccessFilter, GridRequest, SearchDocument, SearchRequest, StoredSummary};

/// On-disk Tantivy index format version. Tracks Tantivy schema, tokenizer rules,
/// `StoredSummary` layout, `name_initial` Unicode alphabetic classification, and
/// the `community_rating` NULL sentinel (`< 0.0`). Bump whenever an incompatible
/// indexing change requires wiping local segments and `sync.seq` for a clean rebuild.
pub const INDEX_FORMAT_VERSION: u32 = 2;
const FORMAT_VERSION_FILE: &str = "format.ver";

const DEFAULT_WRITER_HEAP_BYTES: usize = 16 * 1024 * 1024;
const MAX_PREFIX_QUERY_CHARS: usize = 12;
const PREMIERE_DAY_MISSING: i64 = i64::MIN;

#[cfg(target_env = "gnu")]
fn trim_glibc_heap() {
    extern "C" {
        fn malloc_trim(pad: usize) -> i32;
    }
    unsafe {
        let _ = malloc_trim(0);
    }
}

#[cfg(not(target_env = "gnu"))]
fn trim_glibc_heap() {}

#[derive(Clone, Copy)]
pub struct Fields {
    pub item_id: Field,
    pub library_id: Field,
    pub kind: Field,
    pub title: Field,
    pub original_title: Field,
    pub title_prefix: Field,
    pub title_cjk: Field,
    pub search_extra: Field,
    pub sort_title_key: Field,
    pub name_initial: Field,
    pub release_year: Field,
    pub premiere_day: Field,
    pub added_at_ms: Field,
    pub community_rating: Field,
    pub parental_rating: Field,
    pub genres: Field,
    pub tags: Field,
    pub entity_ids: Field,
    pub video_codecs: Field,
    pub max_height: Field,
    pub summary_json: Field,
}

mod grid_windows;

/// Shared reader. Rank windows belong to a specific Tantivy searcher generation.
pub struct SearchReader {
    windows: grid_windows::GridWindows,
    reader: IndexReader,
    fields: Fields,
}

/// Dedicated single-thread writer handle that lazily opens IndexWriter on the
/// first mutation and drops it after an idle window so read-only / idle nodes
/// hold zero writer arena memory while keeping the mmap IndexReader hot.
pub struct SearchWriter {
    index: Index,
    writer_heap_bytes: usize,
    writer: Option<IndexWriter>,
    dirty: bool,
    reader: Arc<SearchReader>,
    fields: Fields,
}

fn dir_has_entries(dir: &Path) -> io::Result<bool> {
    let mut entries = fs::read_dir(dir)?;
    Ok(entries.next().transpose()?.is_some())
}

fn wipe_dir_contents(dir: &Path) -> io::Result<()> {
    if !dir.exists() {
        return Ok(());
    }
    for entry in fs::read_dir(dir)? {
        let entry = entry?;
        let path = entry.path();
        if entry.file_type()?.is_dir() {
            fs::remove_dir_all(&path)?;
        } else {
            fs::remove_file(&path)?;
        }
    }
    Ok(())
}

fn write_format_version(dir: &Path) -> io::Result<()> {
    let ver_path = dir.join(FORMAT_VERSION_FILE);
    let tmp_path = dir.join(format!("{FORMAT_VERSION_FILE}.tmp"));
    fs::write(&tmp_path, format!("{INDEX_FORMAT_VERSION}\n"))?;
    fs::rename(&tmp_path, &ver_path)?;
    Ok(())
}

pub fn open_engine(
    index_dir: Option<&Path>,
    writer_heap_mb: usize,
) -> tantivy::Result<(Arc<SearchReader>, SearchWriter)> {
    let heap = if writer_heap_mb > 0 {
        writer_heap_mb.clamp(16, 256) * 1024 * 1024
    } else {
        DEFAULT_WRITER_HEAP_BYTES
    };
    let (schema, fields) = build_schema();
    let index = match index_dir {
        Some(dir) => {
            fs::create_dir_all(dir)?;
            let expected_ver = INDEX_FORMAT_VERSION.to_string();
            if dir_has_entries(dir)? {
                let found_ver = fs::read_to_string(dir.join(FORMAT_VERSION_FILE))
                    .ok()
                    .map(|s| s.trim().to_string());
                if found_ver.as_deref() != Some(expected_ver.as_str()) {
                    eprintln!(
                        "goby-search: index format version mismatch in {} (found {:?}, want {}); wiping index directory",
                        dir.display(),
                        found_ver,
                        INDEX_FORMAT_VERSION
                    );
                    wipe_dir_contents(dir)?;
                }
            }
            let mmap = MmapDirectory::open(dir)?;
            let idx = match Index::open_or_create(mmap, schema.clone()) {
                Ok(idx) => idx,
                Err(err) => {
                    if matches!(
                        err,
                        tantivy::TantivyError::SchemaError(_)
                            | tantivy::TantivyError::DataCorruption(_)
                            | tantivy::TantivyError::IncompatibleIndex(_)
                    ) {
                        // Clean-room schema upgrade or corrupted local index: wipe and recreate.
                        let _ = wipe_dir_contents(dir);
                        fs::create_dir_all(dir)?;
                        let fresh = MmapDirectory::open(dir)?;
                        Index::create_in_dir(dir, schema)
                            .or_else(|_| Index::open_or_create(fresh, build_schema().0))?
                    } else {
                        // Preserve index on transient lock contention (LockFailure) or I/O errors.
                        return Err(err);
                    }
                }
            };
            write_format_version(dir)?;
            idx
        }
        None => Index::create_in_ram(schema),
    };
    register_tokenizers(&index);
    let reader = index
        .reader_builder()
        .reload_policy(ReloadPolicy::Manual)
        .try_into()?;
    let shared_reader = Arc::new(SearchReader {
        windows: grid_windows::GridWindows::default(),
        reader,
        fields,
    });
    let search_writer = SearchWriter {
        index,
        writer_heap_bytes: heap,
        writer: None,
        dirty: false,
        reader: Arc::clone(&shared_reader),
        fields,
    };
    Ok((shared_reader, search_writer))
}

impl SearchWriter {
    pub fn has_writer(&self) -> bool {
        self.writer.is_some()
    }

    fn ensure_writer(&mut self) -> tantivy::Result<&mut IndexWriter> {
        if self.writer.is_none() {
            // Single writer thread ensures background indexing never contends with live playback CPU.
            let w = self.index.writer_with_num_threads(1, self.writer_heap_bytes)?;
            self.writer = Some(w);
        }
        Ok(self.writer.as_mut().expect("writer initialized"))
    }

    pub fn release_idle_writer(&mut self) -> tantivy::Result<bool> {
        if let Some(mut writer) = self.writer.take() {
            if self.dirty {
                writer.commit()?;
                self.dirty = false;
                self.reader.reload()?;
            }
            let _ = writer.wait_merging_threads();
            trim_glibc_heap();
            return Ok(true);
        }
        Ok(false)
    }

    pub fn reset(&mut self) -> tantivy::Result<()> {
        if self.writer.is_none() && self.reader.stats().0 == 0 {
            return Ok(());
        }
        let w = self.ensure_writer()?;
        w.delete_all_documents()?;
        w.commit()?;
        self.dirty = false;
        self.reader.reload()?;
        Ok(())
    }

    pub fn upsert_batch(&mut self, docs: &[SearchDocument], commit: bool) -> tantivy::Result<()> {
        let fields = self.fields;
        let mut wrote_any = false;
        for doc in docs {
            if doc.item_id <= 0 {
                continue;
            }
            let w = self.ensure_writer()?;
            let id_term = Term::from_field_u64(fields.item_id, doc.item_id as u64);
            w.delete_term(id_term);
            w.add_document(to_tantivy_doc(fields, doc))?;
            wrote_any = true;
        }
        if wrote_any {
            self.dirty = true;
        }
        if commit {
            self.commit()?;
        }
        Ok(())
    }

    pub fn delete_items(&mut self, item_ids: &[i64], commit: bool) -> tantivy::Result<()> {
        let fields = self.fields;
        let mut wrote_any = false;
        for &id in item_ids {
            if id > 0 {
                let w = self.ensure_writer()?;
                w.delete_term(Term::from_field_u64(fields.item_id, id as u64));
                wrote_any = true;
            }
        }
        if wrote_any {
            self.dirty = true;
        }
        if commit {
            self.commit()?;
        }
        Ok(())
    }

    pub fn delete_library(&mut self, library_id: i64, commit: bool) -> tantivy::Result<()> {
        if library_id > 0 {
            let fields = self.fields;
            let w = self.ensure_writer()?;
            w.delete_term(Term::from_field_u64(fields.library_id, library_id as u64));
            self.dirty = true;
        }
        if commit {
            self.commit()?;
        }
        Ok(())
    }

    pub fn commit(&mut self) -> tantivy::Result<()> {
        if let Some(w) = self.writer.as_mut() {
            w.commit()?;
            self.dirty = false;
        }
        self.reader.reload()?;
        Ok(())
    }
}

impl SearchReader {
    fn reload(&self) -> tantivy::Result<()> {
        self.reader.reload()?;
        let generation = self.reader.searcher().generation().generation_id();
        self.windows.retire_before(generation);
        Ok(())
    }

    pub fn stats(&self) -> (u64, usize) {
        let searcher = self.reader.searcher();
        (searcher.num_docs(), searcher.segment_readers().len())
    }

    pub fn search(&self, req: &SearchRequest) -> tantivy::Result<(Vec<i64>, Vec<StoredSummary>)> {
        let limit = req.limit.clamp(1, 200);
        let q_folded = fold_text(&req.q);
        let q_trimmed = q_folded.trim();
        if q_trimmed.is_empty() {
            return Ok((Vec::new(), Vec::new()));
        }

        let mut must_clauses: Vec<(Occur, Box<dyn Query>)> = Vec::new();
        if !append_access_clauses(&mut must_clauses, self.fields, &req.access, &[]) {
            return Ok((Vec::new(), Vec::new()));
        }
        if !req.kinds.is_empty() {
            let kind_terms: Vec<Term> = req
                .kinds
                .iter()
                .map(|k| Term::from_field_u64(self.fields.kind, encode_kind(k)))
                .collect();
            must_clauses.push((Occur::Must, Box::new(TermSetQuery::new(kind_terms))));
        }

        let mut should_clauses: Vec<(Occur, Box<dyn Query>)> = Vec::new();

        // 1. Leading prefix boost (mirrors COLLATE "C" prefix B-tree priority).
        let prefix_key: String = q_trimmed.chars().take(MAX_PREFIX_QUERY_CHARS).collect();
        if !prefix_key.is_empty() {
            let t = Term::from_field_text(self.fields.title_prefix, &prefix_key);
            should_clauses.push((
                Occur::Should,
                Box::new(BoostQuery::new(
                    Box::new(TermQuery::new(t, IndexRecordOption::Basic)),
                    5.0,
                )),
            ));
        }

        // 2. CJK bigram query (all bigrams must match for multi-char CJK precision).
        let cjk_bigrams = extract_cjk_bigrams(q_trimmed);
        if !cjk_bigrams.is_empty() {
            let cjk_sub: Vec<(Occur, Box<dyn Query>)> = cjk_bigrams
                .iter()
                .map(|bg| {
                    let t = Term::from_field_text(self.fields.title_cjk, bg);
                    (
                        Occur::Must,
                        Box::new(TermQuery::new(t, IndexRecordOption::Basic)) as Box<dyn Query>,
                    )
                })
                .collect();
            should_clauses.push((
                Occur::Should,
                Box::new(BoostQuery::new(
                    Box::new(BooleanQuery::new(cjk_sub)),
                    3.0,
                )),
            ));
        }

        // 3. Folded word tokens across title (3.0), original_title (2.0), and search_extra (1.0).
        let tokens = extract_fold_tokens(q_trimmed);
        if !tokens.is_empty() {
            let build_field_and = |field: Field, boost: f32| -> Box<dyn Query> {
                let subs: Vec<(Occur, Box<dyn Query>)> = tokens
                    .iter()
                    .map(|tok| {
                        let t = Term::from_field_text(field, tok);
                        (
                            Occur::Must,
                            Box::new(TermQuery::new(t, IndexRecordOption::WithFreqs))
                                as Box<dyn Query>,
                        )
                    })
                    .collect();
                Box::new(BoostQuery::new(Box::new(BooleanQuery::new(subs)), boost))
            };
            should_clauses.push((Occur::Should, build_field_and(self.fields.title, 3.0)));
            should_clauses.push((
                Occur::Should,
                build_field_and(self.fields.original_title, 2.0),
            ));
            should_clauses.push((
                Occur::Should,
                build_field_and(self.fields.search_extra, 1.0),
            ));
        }

        if should_clauses.is_empty() {
            return Ok((Vec::new(), Vec::new()));
        }

        must_clauses.push((Occur::Must, Box::new(BooleanQuery::new(should_clauses))));
        let final_query = BooleanQuery::new(must_clauses);

        let searcher = self.reader.searcher();
        let top_docs = searcher.search(&final_query, &TopDocs::with_limit(limit))?;

        // Every returned hit needs its stored projection. Read it once and use
        // that same projection for tie-breaking instead of opening two fast
        // fields and decoding a dictionary ordinal for each matching document.
        let mut summaries = Vec::with_capacity(top_docs.len());
        let mut order = Vec::with_capacity(top_docs.len());
        for (score, addr) in top_docs {
            let (summary, _) = load_stored_summary(&searcher, self.fields.summary_json, addr)
                .ok_or_else(|| {
                    tantivy::TantivyError::SystemError("missing stored search summary".into())
                })?;
            let key = sort_title_key(&summary.sort_title, &summary.title);
            order.push((score, key, summary.id, summaries.len()));
            summaries.push(Some(summary));
        }
        order.sort_unstable_by(|a, b| {
            b.0.partial_cmp(&a.0)
                .unwrap_or(Ordering::Equal)
                .then_with(|| a.1.cmp(&b.1))
                .then_with(|| a.2.cmp(&b.2))
        });
        let (ids, summaries) = order
            .into_iter()
            .map(|(_, _, id, idx)| (id, summaries[idx].take().expect("unique hit index")))
            .unzip();
        Ok((ids, summaries))
    }

    pub fn query_grid(
        &self,
        req: &GridRequest,
    ) -> tantivy::Result<(Vec<i64>, Vec<StoredSummary>, usize)> {
        if let Some(ref inc) = req.include_ids {
            if inc.is_empty() {
                return Ok((Vec::new(), Vec::new(), 0));
            }
        }

        let searcher = self.reader.searcher();
        self.windows.page(&searcher, self.fields.summary_json, req, |window, plan| {
            self.rank_grid(&searcher, window, plan)
        })
    }

    fn rank_grid(
        &self,
        searcher: &Searcher,
        req: &GridRequest,
        plan: Option<grid_windows::Plan>,
    ) -> tantivy::Result<GridResult> {
        let mut clauses: Vec<(Occur, Box<dyn Query>)> = Vec::new();
        if !append_access_clauses(&mut clauses, self.fields, &req.access, &req.library_ids) {
            return Ok(GridResult::default());
        }

        if !req.kinds.is_empty() {
            let terms: Vec<Term> = req
                .kinds
                .iter()
                .map(|k| Term::from_field_u64(self.fields.kind, encode_kind(k)))
                .collect();
            clauses.push((Occur::Must, Box::new(TermSetQuery::new(terms))));
        }

        if !req.genres.is_empty() {
            let terms: Vec<Term> = req
                .genres
                .iter()
                .map(|g| g.trim().to_lowercase())
                .filter(|g| !g.is_empty())
                .map(|g| Term::from_field_text(self.fields.genres, &g))
                .collect();
            if !terms.is_empty() {
                clauses.push((Occur::Must, Box::new(TermSetQuery::new(terms))));
            }
        }

        if !req.tags.is_empty() {
            let terms: Vec<Term> = req
                .tags
                .iter()
                .map(|t| t.trim().to_lowercase())
                .filter(|t| !t.is_empty())
                .map(|t| Term::from_field_text(self.fields.tags, &t))
                .collect();
            if !terms.is_empty() {
                clauses.push((Occur::Must, Box::new(TermSetQuery::new(terms))));
            }
        }

        if req.entity_id > 0 {
            let t = Term::from_field_u64(self.fields.entity_ids, req.entity_id as u64);
            clauses.push((
                Occur::Must,
                Box::new(TermQuery::new(t, IndexRecordOption::Basic)),
            ));
        }

        if !req.years.is_empty() {
            let terms: Vec<Term> = req
                .years
                .iter()
                .map(|&y| Term::from_field_i64(self.fields.release_year, y as i64))
                .collect();
            clauses.push((Occur::Must, Box::new(TermSetQuery::new(terms))));
        } else if req.year_min.is_some() || req.year_max.is_some() {
            let lo = req
                .year_min
                .map(|y| Bound::Included(Term::from_field_i64(self.fields.release_year, y as i64)))
                .unwrap_or(Bound::Unbounded);
            let hi = req
                .year_max
                .map(|y| Bound::Included(Term::from_field_i64(self.fields.release_year, y as i64)))
                .unwrap_or(Bound::Unbounded);
            clauses.push((
                Occur::Must,
                Box::new(RangeQuery::new_term_bounds(
                    "release_year".to_string(),
                    tantivy::schema::Type::I64,
                    &lo,
                    &hi,
                )),
            ));
        }

        let name_sw = req.name_starts_with.trim().to_lowercase();
        let mut name_prefix: Option<Arc<Vec<u8>>> = None;
        if !name_sw.is_empty() {
            if name_sw == "#" {
                let t = Term::from_field_text(self.fields.name_initial, "#");
                clauses.push((
                    Occur::Must,
                    Box::new(TermQuery::new(t, IndexRecordOption::Basic)),
                ));
            } else {
                if let Some(ch) = name_sw.chars().next() {
                    if ch.is_ascii_alphabetic() {
                        let initial = ch.to_ascii_lowercase().to_string();
                        let t = Term::from_field_text(self.fields.name_initial, &initial);
                        clauses.push((
                            Occur::Must,
                            Box::new(TermQuery::new(t, IndexRecordOption::Basic)),
                        ));
                    }
                }
                name_prefix = Some(Arc::new(name_sw.into_bytes()));
            }
        }

        let codec = req.codec.trim().to_lowercase();
        if !codec.is_empty() {
            let t = Term::from_field_text(self.fields.video_codecs, &codec);
            clauses.push((
                Occur::Must,
                Box::new(TermQuery::new(t, IndexRecordOption::Basic)),
            ));
        }

        if req.min_height > 0 || req.max_height > 0 {
            let lo = if req.min_height > 0 {
                Bound::Included(Term::from_field_i64(
                    self.fields.max_height,
                    req.min_height as i64,
                ))
            } else {
                Bound::Unbounded
            };
            let hi = if req.max_height > 0 {
                Bound::Included(Term::from_field_i64(
                    self.fields.max_height,
                    req.max_height as i64,
                ))
            } else {
                Bound::Unbounded
            };
            clauses.push((
                Occur::Must,
                Box::new(RangeQuery::new_term_bounds(
                    "max_height".to_string(),
                    tantivy::schema::Type::I64,
                    &lo,
                    &hi,
                )),
            ));
        }

        let query: Box<dyn Query> = if clauses.is_empty() {
            Box::new(AllQuery)
        } else {
            Box::new(BooleanQuery::new(clauses))
        };

        let sort_mode = SortMode::parse(&req.sort_by);
        let include_set: Option<Arc<HashSet<i64>>> = req
            .include_ids
            .as_ref()
            .map(|ids| Arc::new(ids.iter().copied().collect()));
        let exclude_set: Option<Arc<HashSet<i64>>> = if req.exclude_ids.is_empty() {
            None
        } else {
            Some(Arc::new(req.exclude_ids.iter().copied().collect()))
        };

        let collector = GridCollector {
            sort_mode,
            desc: req.desc,
            offset: req.offset,
            limit: req.limit,
            include_ids: include_set,
            exclude_ids: exclude_set,
            name_prefix,
        };

        if let Some(plan) = plan {
            let ranks = plan.get_or_build(|| {
                let full = GridCollector { offset: 0, limit: usize::MAX, ..collector };
                let mut ranks = searcher.search(&query, &full)?;
                ranks.sort_segments();
                for seg in &mut ranks.active {
                    seg.entries.shrink_to_fit();
                }
                Ok(ranks)
            })?;
            return ranks.page(req.offset, req.limit);
        }
        let mut ranks = searcher.search(&query, &collector)?;
        ranks.select(req.offset, req.limit)
    }
}

fn load_stored_summary(
    searcher: &Searcher,
    summary_field: Field,
    addr: DocAddress,
) -> Option<(StoredSummary, usize)> {
    let doc: TantivyDocument = searcher.doc(addr).ok()?;
    let raw = doc.get_first(summary_field)?.as_bytes()?;
    Some((serde_json::from_slice(raw).ok()?, raw.len()))
}

fn to_tantivy_doc(fields: Fields, d: &SearchDocument) -> TantivyDocument {
    let mut doc = TantivyDocument::new();
    doc.add_u64(fields.item_id, d.item_id as u64);
    doc.add_u64(fields.library_id, d.library_id as u64);
    doc.add_u64(fields.kind, encode_kind(&d.kind));

    doc.add_text(fields.title, &d.title);
    if !d.original_title.is_empty() {
        doc.add_text(fields.original_title, &d.original_title);
    }

    doc.add_text(fields.title_prefix, &d.title);
    if !d.original_title.is_empty() {
        doc.add_text(fields.title_prefix, &d.original_title);
    }

    doc.add_text(fields.title_cjk, &d.title);
    if !d.original_title.is_empty() {
        doc.add_text(fields.title_cjk, &d.original_title);
    }

    let mut extra_parts: Vec<String> = Vec::new();
    if d.release_year > 0 {
        extra_parts.push(d.release_year.to_string());
    }
    for g in &d.genres {
        let norm = g.trim().to_lowercase();
        if !norm.is_empty() {
            doc.add_text(fields.genres, &norm);
            extra_parts.push(norm);
        }
    }
    for t in &d.tags {
        let norm = t.trim().to_lowercase();
        if !norm.is_empty() {
            doc.add_text(fields.tags, &norm);
            extra_parts.push(norm);
        }
    }
    for name in &d.entity_names {
        let trimmed = name.trim();
        if !trimmed.is_empty() {
            extra_parts.push(trimmed.to_string());
        }
    }
    if !extra_parts.is_empty() {
        doc.add_text(fields.search_extra, &extra_parts.join(" "));
    }

    let sort_key = sort_title_key(&d.sort_title, &d.title);
    doc.add_bytes(fields.sort_title_key, sort_key.as_bytes());
    doc.add_text(fields.name_initial, &name_initial_key(&sort_key));

    doc.add_i64(fields.release_year, d.release_year as i64);
    doc.add_i64(
        fields.premiere_day,
        d.premiere_day.unwrap_or(PREMIERE_DAY_MISSING),
    );
    doc.add_i64(fields.added_at_ms, d.added_at_ms);
    doc.add_f64(fields.community_rating, d.community_rating as f64);
    doc.add_i64(fields.parental_rating, d.parental_rating as i64);

    for &eid in &d.entity_ids {
        if eid > 0 {
            doc.add_u64(fields.entity_ids, eid as u64);
        }
    }
    for c in &d.video_codecs {
        let norm = c.trim().to_lowercase();
        if !norm.is_empty() {
            doc.add_text(fields.video_codecs, &norm);
        }
    }
    doc.add_i64(fields.max_height, d.max_height as i64);

    let summary = StoredSummary::from(d);
    if let Ok(bytes) = serde_json::to_vec(&summary) {
        doc.add_bytes(fields.summary_json, bytes);
    }
    doc
}

fn build_schema() -> (Schema, Fields) {
    let mut sb = Schema::builder();

    let u64_idx_fast = NumericOptions::default().set_indexed().set_fast();
    let i64_idx_fast = NumericOptions::default().set_indexed().set_fast();
    let f64_fast = NumericOptions::default().set_fast();

    let item_id = sb.add_u64_field("item_id", u64_idx_fast.clone().set_stored());
    let library_id = sb.add_u64_field("library_id", u64_idx_fast.clone());
    let kind = sb.add_u64_field("kind", u64_idx_fast);

    let fold_opts = TextOptions::default().set_indexing_options(
        TextFieldIndexing::default()
            .set_tokenizer(TOKENIZER_FOLD)
            .set_index_option(IndexRecordOption::WithFreqs),
    );
    let cjk_opts = TextOptions::default().set_indexing_options(
        TextFieldIndexing::default()
            .set_tokenizer(TOKENIZER_CJK_BIGRAM)
            .set_index_option(IndexRecordOption::Basic),
    );
    let prefix_opts = TextOptions::default().set_indexing_options(
        TextFieldIndexing::default()
            .set_tokenizer(TOKENIZER_EDGE_PREFIX)
            .set_index_option(IndexRecordOption::Basic),
    );

    let title = sb.add_text_field("title", fold_opts.clone());
    let original_title = sb.add_text_field("original_title", fold_opts.clone());
    let title_prefix = sb.add_text_field("title_prefix", prefix_opts);
    let title_cjk = sb.add_text_field("title_cjk", cjk_opts);
    let search_extra = sb.add_text_field("search_extra", fold_opts);

    let sort_title_key = sb.add_bytes_field("sort_title_key", BytesOptions::default().set_fast());
    let name_initial = sb.add_text_field("name_initial", STRING);
    let release_year = sb.add_i64_field("release_year", i64_idx_fast.clone());
    let premiere_day = sb.add_i64_field("premiere_day", NumericOptions::default().set_fast());
    let added_at_ms = sb.add_i64_field("added_at_ms", NumericOptions::default().set_fast());
    let community_rating = sb.add_f64_field("community_rating", f64_fast);
    let parental_rating = sb.add_i64_field("parental_rating", i64_idx_fast.clone());

    let genres = sb.add_text_field("genres", STRING | FAST);
    let tags = sb.add_text_field("tags", STRING | FAST);
    let entity_ids = sb.add_u64_field("entity_ids", INDEXED);
    let video_codecs = sb.add_text_field("video_codecs", STRING);
    let max_height = sb.add_i64_field("max_height", i64_idx_fast);
    let summary_json = sb.add_bytes_field("summary_json", BytesOptions::default().set_stored());

    let fields = Fields {
        item_id,
        library_id,
        kind,
        title,
        original_title,
        title_prefix,
        title_cjk,
        search_extra,
        sort_title_key,
        name_initial,
        release_year,
        premiere_day,
        added_at_ms,
        community_rating,
        parental_rating,
        genres,
        tags,
        entity_ids,
        video_codecs,
        max_height,
        summary_json,
    };
    let _ = STORED;
    (sb.build(), fields)
}

fn register_tokenizers(index: &Index) {
    let mgr = index.tokenizers();
    mgr.register(TOKENIZER_FOLD, FoldTokenizer);
    mgr.register(TOKENIZER_CJK_BIGRAM, CjkBigramTokenizer);
    mgr.register(TOKENIZER_EDGE_PREFIX, EdgePrefixTokenizer);
}

fn encode_kind(kind: &str) -> u64 {
    match kind.trim().to_ascii_lowercase().as_str() {
        "movie" => 1,
        "series" => 2,
        "season" => 3,
        "episode" => 4,
        "album" => 5,
        "track" => 6,
        _ => 7,
    }
}

fn name_initial_key(s: &str) -> String {
    match s.trim().chars().next() {
        Some(ch) if ch.is_alphabetic() => ch.to_lowercase().to_string(),
        _ => "#".to_string(),
    }
}

fn append_access_clauses(
    clauses: &mut Vec<(Occur, Box<dyn Query>)>,
    fields: Fields,
    access: &AccessFilter,
    requested_libs: &[i64],
) -> bool {
    let effective_libs: Option<Vec<i64>> = if !requested_libs.is_empty() {
        if access.all_libraries {
            Some(requested_libs.to_vec())
        } else {
            let allowed: HashSet<i64> = access.allowed_library_ids.iter().copied().collect();
            let filtered: Vec<i64> = requested_libs
                .iter()
                .copied()
                .filter(|id| allowed.contains(id))
                .collect();
            if filtered.is_empty() {
                return false;
            }
            Some(filtered)
        }
    } else if !access.all_libraries {
        if access.allowed_library_ids.is_empty() {
            return false;
        }
        Some(access.allowed_library_ids.clone())
    } else {
        None
    };

    if let Some(libs) = effective_libs {
        let terms: Vec<Term> = libs
            .into_iter()
            .map(|id| Term::from_field_u64(fields.library_id, id as u64))
            .collect();
        clauses.push((Occur::Must, Box::new(TermSetQuery::new(terms))));
    }

    if let Some(max_rating) = access.max_parental_rating {
        let lo = Bound::Unbounded;
        let hi = Bound::Included(Term::from_field_i64(
            fields.parental_rating,
            max_rating as i64,
        ));
        clauses.push((
            Occur::Must,
            Box::new(RangeQuery::new_term_bounds(
                "parental_rating".to_string(),
                tantivy::schema::Type::I64,
                &lo,
                &hi,
            )),
        ));
    }

    if !access.blocked_tags.is_empty() {
        let terms: Vec<Term> = access
            .blocked_tags
            .iter()
            .map(|t| t.trim().to_lowercase())
            .filter(|t| !t.is_empty())
            .map(|t| Term::from_field_text(fields.tags, &t))
            .collect();
        if !terms.is_empty() {
            clauses.push((Occur::MustNot, Box::new(TermSetQuery::new(terms))));
        }
    }

    true
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum SortMode {
    SortTitle,
    AddedAt,
    PremiereDate,
    CommunityRating,
}

impl SortMode {
    fn parse(raw: &str) -> Self {
        match raw.trim().to_ascii_lowercase().as_str() {
            "added_at" => SortMode::AddedAt,
            "premiere_date" => SortMode::PremiereDate,
            "community_rating" => SortMode::CommunityRating,
            _ => SortMode::SortTitle,
        }
    }
}

#[derive(Default)]
struct GridResult {
    hits: Vec<(i64, DocAddress)>,
    total: usize,
}

struct GridCollector {
    sort_mode: SortMode,
    desc: bool,
    offset: usize,
    limit: usize,
    include_ids: Option<Arc<HashSet<i64>>>,
    exclude_ids: Option<Arc<HashSet<i64>>>,
    name_prefix: Option<Arc<Vec<u8>>>,
}

#[derive(Clone, Copy, Debug)]
enum SegSortVal {
    Ord(Option<u64>),
    Int(i64),
    NullableInt(Option<i64>),
    NullableFloat(Option<f64>),
}

#[derive(Clone, Copy, Debug)]
struct SegGridEntry {
    val: SegSortVal,
    item_id: i64,
    doc: DocId,
    desc: bool,
}

impl SegGridEntry {
    #[inline]
    fn cmp_output(&self, other: &Self) -> Ordering {
        let ordered = match (self.val, other.val) {
            (SegSortVal::NullableInt(a), SegSortVal::NullableInt(b)) => match (a, b) {
                (Some(av), Some(bv)) => {
                    let c = av.cmp(&bv);
                    if self.desc {
                        c.reverse()
                    } else {
                        c
                    }
                }
                (Some(_), None) => Ordering::Less,
                (None, Some(_)) => Ordering::Greater,
                (None, None) => Ordering::Equal,
            },
            (SegSortVal::NullableFloat(a), SegSortVal::NullableFloat(b)) => match (a, b) {
                (Some(av), Some(bv)) => {
                    let c = av.total_cmp(&bv);
                    if self.desc {
                        c.reverse()
                    } else {
                        c
                    }
                }
                (Some(_), None) => Ordering::Less,
                (None, Some(_)) => Ordering::Greater,
                (None, None) => Ordering::Equal,
            },
            _ => {
                let primary = match (self.val, other.val) {
                    (SegSortVal::Ord(a), SegSortVal::Ord(b)) => a.cmp(&b),
                    (SegSortVal::Int(a), SegSortVal::Int(b)) => a.cmp(&b),
                    _ => Ordering::Equal,
                };
                if self.desc {
                    primary.reverse()
                } else {
                    primary
                }
            }
        };
        ordered.then_with(|| {
            if self.desc {
                other.item_id.cmp(&self.item_id)
            } else {
                self.item_id.cmp(&other.item_id)
            }
        })
    }
}

impl PartialEq for SegGridEntry {
    fn eq(&self, other: &Self) -> bool {
        self.cmp_output(other) == Ordering::Equal
    }
}
impl Eq for SegGridEntry {}

impl PartialOrd for SegGridEntry {
    fn partial_cmp(&self, other: &Self) -> Option<Ordering> {
        Some(self.cmp(other))
    }
}
impl Ord for SegGridEntry {
    fn cmp(&self, other: &Self) -> Ordering {
        self.cmp_output(other)
    }
}

struct SegmentGridFruit {
    total: usize,
    segment_ord: u32,
    bytes_col: Option<tantivy::columnar::BytesColumn>,
    entries: Vec<SegGridEntry>,
}

const DEEP_COLLECT_FLAT_THRESHOLD: usize = 2048;

struct GridSegmentCollector {
    segment_ord: u32,
    sort_mode: SortMode,
    desc: bool,
    keep_k: usize,
    include_ids: Option<Arc<HashSet<i64>>>,
    exclude_ids: Option<Arc<HashSet<i64>>>,
    name_prefix: Option<Arc<Vec<u8>>>,
    item_id_col: Option<tantivy::columnar::Column<u64>>,
    int_col: Option<tantivy::columnar::Column<i64>>,
    float_col: Option<tantivy::columnar::Column<f64>>,
    bytes_col: Option<tantivy::columnar::BytesColumn>,
    prefix_col: Option<tantivy::columnar::BytesColumn>,
    prefix_buf: Vec<u8>,
    total: usize,
    heap: BinaryHeap<SegGridEntry>,
    flat: Vec<SegGridEntry>,
}

fn resolve_entry_bytes(
    bytes_col: &Option<tantivy::columnar::BytesColumn>,
    ord_opt: Option<u64>,
    buf: &mut Vec<u8>,
) {
    buf.clear();
    if let (Some(bc), Some(ord)) = (bytes_col, ord_opt) {
        let _ = bc.ord_to_bytes(ord, buf);
    }
}

// Title ordinals are segment-local. For all other sort modes the normal
// comparator already handles missing values, direction and the item ID tie.
fn cmp_resolved(
    a: &SegGridEntry,
    a_bytes: &[u8],
    b: &SegGridEntry,
    b_bytes: &[u8],
) -> Ordering {
    if matches!(a.val, SegSortVal::Ord(_)) {
        let order = a_bytes.cmp(b_bytes).then_with(|| a.item_id.cmp(&b.item_id));
        if a.desc { order.reverse() } else { order }
    } else {
        a.cmp_output(b)
    }
}

fn cmp_entry_to_pivot(
    col: &Option<tantivy::columnar::BytesColumn>,
    entry: &SegGridEntry,
    buf: &mut Vec<u8>,
    pivot: &SegGridEntry,
    pivot_bytes: &[u8],
) -> Ordering {
    if let SegSortVal::Ord(ord) = entry.val {
        resolve_entry_bytes(col, ord, buf);
    }
    cmp_resolved(entry, buf, pivot, pivot_bytes)
}

fn resolve_head(seg: &SegmentGridFruit, pos: usize, buf: &mut Vec<u8>) {
    if let Some(entry) = seg.entries.get(pos) {
        if let SegSortVal::Ord(ord) = entry.val {
            resolve_entry_bytes(&seg.bytes_col, ord, buf);
        }
    }
}

struct GridRanks {
    total: usize,
    active: Vec<SegmentGridFruit>,
}

impl Collector for GridCollector {
    type Fruit = GridRanks;
    type Child = GridSegmentCollector;

    fn for_segment(
        &self,
        segment_local_id: u32,
        segment_reader: &SegmentReader,
    ) -> tantivy::Result<Self::Child> {
        let ff = segment_reader.fast_fields();
        let item_id_col = ff.u64("item_id").ok();
        let (int_col, float_col, bytes_col) = match self.sort_mode {
            SortMode::SortTitle => (None, None, ff.bytes("sort_title_key").ok().flatten()),
            SortMode::AddedAt => (ff.i64("added_at_ms").ok(), None, None),
            SortMode::PremiereDate => (ff.i64("premiere_day").ok(), None, None),
            SortMode::CommunityRating => (None, ff.f64("community_rating").ok(), None),
        };
        let prefix_col = if self.name_prefix.is_some() {
            ff.bytes("sort_title_key").ok().flatten()
        } else {
            None
        };
        let keep_k = self.offset.saturating_add(self.limit);
        let use_flat = keep_k > DEEP_COLLECT_FLAT_THRESHOLD;
        Ok(GridSegmentCollector {
            segment_ord: segment_local_id,
            sort_mode: self.sort_mode,
            desc: self.desc,
            keep_k,
            include_ids: self.include_ids.clone(),
            exclude_ids: self.exclude_ids.clone(),
            name_prefix: self.name_prefix.clone(),
            item_id_col,
            int_col,
            float_col,
            bytes_col,
            prefix_col,
            prefix_buf: if self.name_prefix.is_some() {
                Vec::with_capacity(64)
            } else {
                Vec::new()
            },
            total: 0,
            heap: if use_flat {
                BinaryHeap::new()
            } else {
                BinaryHeap::with_capacity(keep_k.min(2048) + 1)
            },
            flat: if use_flat {
                Vec::with_capacity(4096)
            } else {
                Vec::new()
            },
        })
    }

    fn requires_scoring(&self) -> bool {
        false
    }

    fn merge_fruits(
        &self,
        segment_fruits: Vec<SegmentGridFruit>,
    ) -> tantivy::Result<GridRanks> {
        let mut total = 0usize;
        let mut active: Vec<SegmentGridFruit> = Vec::with_capacity(segment_fruits.len());
        for sf in segment_fruits {
            total += sf.total;
            if !sf.entries.is_empty() {
                active.push(sf);
            }
        }
        Ok(GridRanks { total, active })
    }
}

impl GridRanks {
    fn sort_segments(&mut self) {
        for seg in &mut self.active {
            seg.entries.sort_unstable_by(|a, b| a.cmp_output(b));
        }
    }

    fn select(&mut self, offset: usize, limit: usize) -> tantivy::Result<GridResult> {
        let total = self.total;
        let active = &mut self.active;
        if limit == 0 || offset >= total || active.is_empty() {
            return Ok(GridResult {
                hits: Vec::new(),
                total,
            });
        }

        // Fast Path A: single non-empty segment -> O(N) pure integer/ordinal selection,
        // ZERO ord_to_bytes lookups and ZERO String allocations even at offset=40,000!
        if active.len() == 1 {
            let mut seg = active.pop().unwrap();
            let n = seg.entries.len();
            if offset >= n {
                return Ok(GridResult {
                    hits: Vec::new(),
                    total,
                });
            }
            if offset > 0 {
                seg.entries
                    .select_nth_unstable_by(offset, |a, b| a.cmp_output(b));
            }
            let tail = &mut seg.entries[offset..];
            let take = limit.min(tail.len());
            if take < tail.len() {
                tail.select_nth_unstable_by(take, |a, b| a.cmp_output(b));
            }
            let page_slice = &mut tail[..take];
            page_slice.sort_unstable_by(|a, b| a.cmp_output(b));
            let hits = page_slice
                .iter()
                .map(|e| (e.item_id, DocAddress::new(seg.segment_ord, e.doc)))
                .collect();
            return Ok(GridResult { hits, total });
        }

        self.sort_segments();
        self.page(offset, limit)
    }

    // Immutable sorted segment runs can serve arbitrary offsets. Order-statistic
    // selection resolves only the pivots and the heads needed by the page.
    fn page(&self, offset: usize, limit: usize) -> tantivy::Result<GridResult> {
        let total = self.total;
        if limit == 0 || offset >= total {
            return Ok(GridResult { hits: Vec::new(), total });
        }
        let active = &self.active;
        let s_count = active.len();
        let mut start = vec![0usize; s_count];
        let mut end: Vec<usize> = active.iter().map(|s| s.entries.len()).collect();
        let mut rem = offset;
        let mut pivot_buf = Vec::with_capacity(64);
        let mut probe_buf = Vec::with_capacity(64);
        let mut less_counts = vec![0usize; s_count];
        let mut le_counts = vec![0usize; s_count];

        while rem > 0 {
            let mut longest_idx = None;
            let mut longest_len = 0usize;
            let mut non_empty = 0usize;
            for s in 0..s_count {
                let len = end[s].saturating_sub(start[s]);
                if len > 0 {
                    non_empty += 1;
                    if len > longest_len {
                        longest_len = len;
                        longest_idx = Some(s);
                    }
                }
            }
            let Some(p) = longest_idx else {
                break;
            };
            if non_empty == 1 {
                start[p] = (start[p] + rem).min(end[p]);
                rem = 0;
                break;
            }

            let mid = start[p] + (end[p] - start[p]) / 2;
            let pivot = active[p].entries[mid];
            if let SegSortVal::Ord(ord_opt) = pivot.val {
                resolve_entry_bytes(&active[p].bytes_col, ord_opt, &mut pivot_buf);
            } else {
                pivot_buf.clear();
            }

            let mut total_less = 0usize;
            let mut total_le = 0usize;
            for s in 0..s_count {
                if start[s] >= end[s] {
                    less_counts[s] = 0;
                    le_counts[s] = 0;
                    continue;
                }
                let slice = &active[s].entries[start[s]..end[s]];
                let col = &active[s].bytes_col;
                let less = slice.partition_point(|e| {
                    cmp_entry_to_pivot(col, e, &mut probe_buf, &pivot, &pivot_buf)
                        == Ordering::Less
                });
                let le = less
                    + slice[less..].partition_point(|e| {
                        cmp_entry_to_pivot(col, e, &mut probe_buf, &pivot, &pivot_buf)
                            != Ordering::Greater
                    });
                less_counts[s] = less;
                le_counts[s] = le;
                total_less += less;
                total_le += le;
            }

            if rem < total_less {
                for s in 0..s_count {
                    end[s] = start[s] + less_counts[s];
                }
            } else if rem >= total_le {
                for s in 0..s_count {
                    start[s] += le_counts[s];
                }
                rem -= total_le;
            } else {
                for s in 0..s_count {
                    start[s] += less_counts[s];
                }
                rem -= total_less;
                // The remaining offset, if any, lies inside the equal run.
                break;
            }
        }

        // Only the winning segment changes its head in a k-way merge. Keep
        // the resolved title for all others instead of decoding both sides
        // of every comparison from the term dictionaries again.
        let mut heads = vec![Vec::new(); s_count];
        for s in 0..s_count {
            resolve_head(&active[s], start[s], &mut heads[s]);
        }
        let take = limit.min(total - offset);
        let mut hits = Vec::with_capacity(take);
        while hits.len() < take {
            let winner = (0..s_count)
                .filter(|&s| start[s] < active[s].entries.len())
                .min_by(|&a, &b| {
                    cmp_resolved(
                        &active[a].entries[start[a]],
                        &heads[a],
                        &active[b].entries[start[b]],
                        &heads[b],
                    )
                });
            let Some(s) = winner else { break };
            let e = active[s].entries[start[s]];
            start[s] += 1;
            if rem > 0 {
                rem -= 1;
            } else {
                hits.push((e.item_id, DocAddress::new(active[s].segment_ord, e.doc)));
            }
            resolve_head(&active[s], start[s], &mut heads[s]);
        }
        Ok(GridResult { hits, total })
    }
}

impl SegmentCollector for GridSegmentCollector {
    type Fruit = SegmentGridFruit;

    fn collect(&mut self, doc: DocId, _score: Score) {
        let item_id = self
            .item_id_col
            .as_ref()
            .and_then(|c| c.first(doc))
            .unwrap_or(0) as i64;
        if item_id <= 0 {
            return;
        }
        if let Some(ref inc) = self.include_ids {
            if !inc.contains(&item_id) {
                return;
            }
        }
        if let Some(ref exc) = self.exclude_ids {
            if exc.contains(&item_id) {
                return;
            }
        }
        if let Some(ref prefix) = self.name_prefix {
            let ord = self.prefix_col.as_ref().and_then(|bc| bc.ords().first(doc));
            resolve_entry_bytes(&self.prefix_col, ord, &mut self.prefix_buf);
            let trimmed = match std::str::from_utf8(&self.prefix_buf) {
                Ok(s) => s.trim_start().as_bytes(),
                Err(_) => self.prefix_buf.as_slice(),
            };
            if !trimmed.starts_with(prefix.as_slice()) {
                return;
            }
        }
        self.total += 1;
        if self.keep_k == 0 {
            return;
        }

        // Within a single Tantivy segment, BytesColumn ordinals are strictly
        // lexicographically ordered. Compare raw u64 ordinals here with zero
        // allocations and zero SSTable lookups, resolving bytes only for the
        // top `keep_k` winners in `harvest()`.
        let val = match self.sort_mode {
            SortMode::SortTitle => {
                let ord = self.bytes_col.as_ref().and_then(|bc| bc.ords().first(doc));
                SegSortVal::Ord(ord)
            }
            SortMode::AddedAt => {
                let v = self
                    .int_col
                    .as_ref()
                    .and_then(|c| c.first(doc))
                    .unwrap_or(0);
                SegSortVal::Int(v)
            }
            SortMode::PremiereDate => {
                let v = self
                    .int_col
                    .as_ref()
                    .and_then(|c| c.first(doc))
                    .unwrap_or(PREMIERE_DAY_MISSING);
                let opt = if v == PREMIERE_DAY_MISSING {
                    None
                } else {
                    Some(v)
                };
                SegSortVal::NullableInt(opt)
            }
            SortMode::CommunityRating => {
                let opt = self
                    .float_col
                    .as_ref()
                    .and_then(|c| c.first(doc))
                    .filter(|&v| v.is_finite() && v >= 0.0);
                SegSortVal::NullableFloat(opt)
            }
        };

        let entry = SegGridEntry {
            val,
            item_id,
            doc,
            desc: self.desc,
        };
        if self.keep_k > DEEP_COLLECT_FLAT_THRESHOLD {
            self.flat.push(entry);
        } else if self.heap.len() < self.keep_k {
            self.heap.push(entry);
        } else if let Some(worst) = self.heap.peek() {
            if entry.cmp_output(worst) == Ordering::Less {
                self.heap.pop();
                self.heap.push(entry);
            }
        }
    }

    fn harvest(mut self) -> Self::Fruit {
        let entries = if self.keep_k > DEEP_COLLECT_FLAT_THRESHOLD {
            if self.flat.len() > self.keep_k {
                self.flat
                    .select_nth_unstable_by(self.keep_k, |a, b| a.cmp_output(b));
                self.flat.truncate(self.keep_k);
            }
            self.flat
        } else {
            self.heap.into_vec()
        };
        SegmentGridFruit {
            total: self.total,
            segment_ord: self.segment_ord,
            bytes_col: self.bytes_col,
            entries,
        }
    }
}

fn sort_title_key(sort_title: &str, title: &str) -> String {
    if sort_title.trim().is_empty() {
        title.to_lowercase()
    } else {
        sort_title.to_lowercase()
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::wire::{AccessFilter, GridRequest, SearchDocument, SearchRequest};

    fn make_doc(item_id: i64, sort_title: &str) -> SearchDocument {
        SearchDocument {
            item_id,
            library_id: 1,
            kind: "movie".to_string(),
            title: sort_title.to_string(),
            sort_title: sort_title.to_string(),
            original_title: String::new(),
            release_year: 2020,
            premiere_date: String::new(),
            premiere_day: None,
            added_at_ms: item_id * 100,
            parental_rating: 0,
            community_rating: 7.5,
            poster_blob_key: String::new(),
            backdrop_blob_key: String::new(),
            duration_ms: 60000,
            series_id: 0,
            parent_id: 0,
            group_num: 0,
            item_num: 0,
            genres: vec![],
            tags: vec![],
            entity_ids: vec![],
            entity_names: vec![],
            video_codecs: vec![],
            max_height: 1080,
        }
    }

    fn base_grid_req(sort_by: &str) -> GridRequest {
        GridRequest {
            access: AccessFilter {
                all_libraries: true,
                allowed_library_ids: vec![],
                max_parental_rating: None,
                blocked_tags: vec![],
            },
            library_ids: vec![1],
            kinds: vec!["movie".to_string()],
            genres: vec![],
            tags: vec![],
            entity_id: 0,
            year_min: None,
            year_max: None,
            years: vec![],
            name_starts_with: String::new(),
            codec: String::new(),
            min_height: 0,
            max_height: 0,
            include_ids: None,
            exclude_ids: vec![],
            sort_by: sort_by.to_string(),
            desc: false,
            offset: 0,
            limit: 20,
        }
    }

    #[test]
    fn grid_ordinal_sort_matches_lexicographic_order_across_segments() {
        let (reader, mut writer) = open_engine(None, 16).expect("open_engine");
        // Commit two separate segments to verify per-segment ordinal pruning + cross-segment merge.
        writer
            .upsert_batch(
                &[make_doc(1, "delta"), make_doc(2, "alpha"), make_doc(3, "charlie")],
                true,
            )
            .expect("seg1");
        writer
            .upsert_batch(
                &[make_doc(4, "bravo"), make_doc(5, "alpha"), make_doc(6, "echo")],
                true,
            )
            .expect("seg2");

        let mut req = base_grid_req("sort_title");
        req.offset = 1;
        req.limit = 3;

        let (ids_asc, _, total_asc) = reader.query_grid(&req).expect("asc");
        assert_eq!(total_asc, 6);
        // Sorted asc: [(alpha,2), (alpha,5), (bravo,4), (charlie,3), (delta,1), (echo,6)]
        assert_eq!(ids_asc, vec![5, 4, 3]);

        req.desc = true;
        req.offset = 0;
        req.limit = 4;
        let (ids_desc, _, total_desc) = reader.query_grid(&req).expect("desc");
        assert_eq!(total_desc, 6);
        // Sorted desc: [(echo,6), (delta,1), (charlie,3), (bravo,4), ...]
        assert_eq!(ids_desc, vec![6, 1, 3, 4]);
    }

    #[test]
    fn search_ties_preserve_sort_key_id_and_summary_alignment() {
        let (reader, mut writer) = open_engine(None, 16).expect("open_engine");
        for (id, sort_title) in [(3, "Z"), (2, "ALPHA"), (4, "  "), (1, "alpha")] {
            let mut doc = make_doc(id, "Identical");
            doc.sort_title = sort_title.into();
            writer.upsert_batch(&[doc], true).expect("index");
        }
        let (ids, summaries) = reader
            .search(&SearchRequest {
                q: "identical".into(),
                access: AccessFilter {
                    all_libraries: true,
                    ..Default::default()
                },
                kinds: vec![],
                limit: 10,
            })
            .expect("search");
        assert_eq!(ids, vec![1, 2, 4, 3]);
        assert_eq!(ids, summaries.iter().map(|s| s.id).collect::<Vec<_>>());
    }

    #[test]
    fn search_word_level_edge_prefixes_and_accented_latin() {
        let (reader, mut writer) = open_engine(None, 16).expect("open_engine");
        writer
            .upsert_batch(
                &[
                    make_doc(10, "The Matrix"),
                    make_doc(11, "The Dark Knight"),
                    make_doc(12, "Café Amélie"),
                ],
                true,
            )
            .expect("index");

        let make_search = |q: &str| SearchRequest {
            q: q.to_string(),
            access: AccessFilter {
                all_libraries: true,
                allowed_library_ids: vec![],
                max_parental_rating: None,
                blocked_tags: vec![],
            },
            kinds: vec![],
            limit: 10,
        };

        let (ids_matr, _) = reader.search(&make_search("matr")).expect("matr");
        assert_eq!(ids_matr, vec![10]);

        let (ids_knigh, _) = reader.search(&make_search("knigh")).expect("knigh");
        assert_eq!(ids_knigh, vec![11]);

        let (ids_cafe, _) = reader.search(&make_search("café")).expect("cafe");
        assert_eq!(ids_cafe, vec![12]);
    }

    #[test]
    fn premiere_date_nulls_last_across_pre_1970_post_1970_and_undated() {
        let (reader, mut writer) = open_engine(None, 16).expect("open_engine");
        let mut pre1970 = make_doc(1, "pre1970");
        pre1970.premiere_date = "1965-05-01".to_string();
        pre1970.premiere_day = Some(-1706);

        let mut epoch = make_doc(2, "epoch1970");
        epoch.premiere_date = "1970-01-01".to_string();
        epoch.premiere_day = Some(0);

        let mut post1970 = make_doc(3, "post1970");
        post1970.premiere_date = "2020-07-16".to_string();
        post1970.premiere_day = Some(18459);

        let undated = make_doc(4, "undated");

        writer.upsert_batch(&[pre1970, undated], true).expect("seg1");
        writer.upsert_batch(&[epoch, post1970], true).expect("seg2");

        let mut req = base_grid_req("premiere_date");
        req.desc = false;
        let (ids_asc, _, total_asc) = reader.query_grid(&req).expect("asc");
        assert_eq!(total_asc, 4);
        assert_eq!(ids_asc, vec![1, 2, 3, 4]);

        req.desc = true;
        let (ids_desc, _, total_desc) = reader.query_grid(&req).expect("desc");
        assert_eq!(total_desc, 4);
        assert_eq!(ids_desc, vec![3, 2, 1, 4]);
    }

    #[test]
    fn grid_arc_exclude_ids_filters_across_segments() {
        let (reader, mut writer) = open_engine(None, 16).expect("open_engine");
        writer
            .upsert_batch(&[make_doc(1, "alpha"), make_doc(2, "bravo")], true)
            .expect("seg1");
        writer
            .upsert_batch(&[make_doc(3, "charlie"), make_doc(4, "delta")], true)
            .expect("seg2");

        let mut req = base_grid_req("sort_title");
        req.exclude_ids = vec![2, 3];
        let (ids, _, total) = reader.query_grid(&req).expect("exclude");
        assert_eq!(total, 2);
        assert_eq!(ids, vec![1, 4]);
    }

    #[test]
    fn deep_offset_multi_segment_kway_selection_matches_full_sort() {
        let (reader, mut writer) = open_engine(None, 16).expect("open_engine");
        // Create 5 distinct segments with interleaved & duplicate sort keys (> DEEP_COLLECT_FLAT_THRESHOLD).
        let mut expected: Vec<(String, i64)> = Vec::new();
        for seg in 0..5i64 {
            let mut batch = Vec::new();
            for j in 0..500i64 {
                let id = seg * 1000 + j + 1;
                // Deliberately create ties across segments and interleaved lexicographic keys.
                let bucket = (j * 7 + seg * 3) % 120;
                let title = format!("movie-{:03}", bucket);
                let mut doc = make_doc(id, &title);
                doc.sort_title = title.clone();
                batch.push(doc);
                expected.push((title, id));
            }
            writer.upsert_batch(&batch, true).expect("commit seg");
        }

        // Ascending full reference order: (sort_title ASC, item_id ASC)
        let mut asc_ref = expected.clone();
        asc_ref.sort_by(|a, b| a.0.cmp(&b.0).then_with(|| a.1.cmp(&b.1)));

        for &(offset, limit) in &[(0usize, 25usize), (500, 30), (2100, 50), (2470, 50), (2500, 20)] {
            let mut req = base_grid_req("sort_title");
            req.desc = false;
            req.offset = offset;
            req.limit = limit;
            let (ids, _, total) = reader.query_grid(&req).expect("asc deep");
            assert_eq!(total, 2500);
            let want: Vec<i64> = asc_ref
                .iter()
                .skip(offset)
                .take(limit)
                .map(|(_, id)| *id)
                .collect();
            assert_eq!(ids, want, "asc mismatch at offset={} limit={}", offset, limit);
        }

        // Descending full reference order: (sort_title DESC, item_id DESC)
        let mut desc_ref = expected;
        desc_ref.sort_by(|a, b| b.0.cmp(&a.0).then_with(|| b.1.cmp(&a.1)));

        for &(offset, limit) in &[(0usize, 25usize), (2100, 50), (2475, 50)] {
            let mut req = base_grid_req("sort_title");
            req.desc = true;
            req.offset = offset;
            req.limit = limit;
            let (ids, _, total) = reader.query_grid(&req).expect("desc deep");
            assert_eq!(total, 2500);
            let want: Vec<i64> = desc_ref
                .iter()
                .skip(offset)
                .take(limit)
                .map(|(_, id)| *id)
                .collect();
            assert_eq!(ids, want, "desc mismatch at offset={} limit={}", offset, limit);
        }
    }

    #[test]
    fn grid_windows_follow_reader_visibility_and_policy() {
        let (reader, mut writer) = open_engine(None, 16).unwrap();
        let mut tagged = make_doc(2, "bravo");
        tagged.tags = vec!["private".into()];
        tagged.parental_rating = 18;
        writer.upsert_batch(&[make_doc(1, "alpha"), tagged], true).unwrap();
        let req = base_grid_req("sort_title");
        let ids = |q: &GridRequest| reader.query_grid(q).unwrap().0;
        assert_eq!(ids(&req), vec![1, 2]);
        let mut restricted = req.clone();
        restricted.access.blocked_tags = vec!["PRIVATE".into()];
        assert_eq!(ids(&restricted), vec![1]);
        restricted.access.blocked_tags.clear();
        restricted.access.max_parental_rating = Some(12);
        assert_eq!(ids(&restricted), vec![1]);
        restricted.access.all_libraries = false;
        restricted.access.allowed_library_ids = vec![2];
        assert!(ids(&restricted).is_empty());
        let mut reversed = req.clone();
        reversed.desc = true;
        assert_eq!(ids(&reversed), vec![2, 1]);
        let mut row = reader.query_grid(&req).unwrap().1;
        row[1].tags.clear();
        assert_eq!(reader.query_grid(&req).unwrap().1[1].tags, vec!["private"]);

        writer.upsert_batch(&[make_doc(3, "aardvark")], false).unwrap();
        assert_eq!(ids(&req), vec![1, 2]);
        writer.release_idle_writer().unwrap();
        assert_eq!(ids(&req), vec![3, 1, 2]);
        writer.delete_items(&[1], true).unwrap();
        assert_eq!(ids(&req), vec![3, 2]);
        writer.delete_library(1, true).unwrap();
        assert!(ids(&req).is_empty());
        writer.upsert_batch(&[make_doc(1, "replacement")], true).unwrap();
        assert_eq!(reader.query_grid(&req).unwrap().1[0].title, "replacement");
        writer.reset().unwrap();
        assert!(ids(&req).is_empty());
    }

    #[test]
    fn promoted_ranks_match_uncached_pages_across_sorts_and_commits() {
        let (reader, mut writer) = open_engine(None, 16).unwrap();
        for block in 0..3 {
            let docs: Vec<_> = (1..=1600).map(|i| {
                let id = block * 1600 + i;
                let mut doc = make_doc(id, &format!("title-{:04}", id * 173 % 521));
                doc.premiere_day = (id % 3 != 0).then_some(id % 41);
                doc.community_rating = if id % 4 == 0 { -1.0 } else { (id % 10) as f32 };
                doc
            }).collect();
            writer.upsert_batch(&docs, true).unwrap();
        }
        for sort in ["sort_title", "added_at", "premiere_date", "community_rating"] {
            for desc in [false, true] {
                let mut req = base_grid_req(sort);
                req.desc = desc;
                req.limit = 24;
                for offset in [2112, 2880, 3792, 2400, 4776, 4799, 4800] {
                    req.offset = offset;
                    let (ids, rows, total) = reader.query_grid(&req).unwrap();
                    let mut uncached = req.clone();
                    uncached.exclude_ids = vec![999999];
                    let direct = reader.query_grid(&uncached).unwrap();
                    assert_eq!(total, 4800);
                    assert_eq!(ids, direct.0, "{sort} desc={desc} at {offset}");
                    assert!(ids.iter().copied().eq(rows.iter().map(|r| r.id)));
                }
            }
        }
        writer.delete_items(&[1, 2], true).unwrap();
        let mut req = base_grid_req("community_rating");
        req.limit = 24;
        req.desc = true;
        req.offset = 2400;
        assert_eq!(reader.query_grid(&req).unwrap().2, 4798);
    }

    #[test]
    fn lazy_writer_opens_on_write_releases_on_idle_and_reopens_cleanly() {
        let (reader, mut writer) = open_engine(None, 16).expect("open_engine");
        assert!(!writer.has_writer(), "writer must not be allocated at startup");
        assert_eq!(reader.stats().0, 0);

        // No-op commit/reset/empty upsert must keep writer unallocated.
        writer.commit().expect("noop commit");
        writer.reset().expect("noop reset");
        writer.upsert_batch(&[], true).expect("empty upsert");
        assert!(!writer.has_writer(), "no-op writes must not allocate writer");

        // First real mutation allocates writer lazily (even without explicit commit).
        writer
            .upsert_batch(&[make_doc(1, "alpha"), make_doc(2, "bravo")], false)
            .expect("upsert");
        assert!(writer.has_writer(), "writer must be allocated on mutation");

        // Idle release commits dirty documents, reloads reader, and drops writer.
        assert!(writer.release_idle_writer().expect("release_idle_writer"));
        assert!(!writer.has_writer(), "writer must be dropped after idle release");
        assert!(!writer.release_idle_writer().expect("second release is noop"));
        assert_eq!(reader.stats().0, 2);

        // Reader remains fully queryable with zero IndexWriter allocated.
        let (ids, _, total) = reader.query_grid(&base_grid_req("sort_title")).expect("grid");
        assert_eq!(total, 2);
        assert_eq!(ids, vec![1, 2]);

        // Subsequent write reopens writer seamlessly.
        writer
            .upsert_batch(&[make_doc(3, "charlie")], true)
            .expect("reopen upsert");
        assert!(writer.has_writer());
        assert_eq!(reader.stats().0, 3);
        assert!(writer.release_idle_writer().expect("final release"));
        assert!(!writer.has_writer());
    }

    struct TestTempDir(std::path::PathBuf);

    impl TestTempDir {
        fn new(label: &str) -> Self {
            use std::sync::atomic::{AtomicU64, Ordering as AtomicOrdering};
            static NEXT_ID: AtomicU64 = AtomicU64::new(1);
            let n = NEXT_ID.fetch_add(1, AtomicOrdering::Relaxed);
            let path = std::env::temp_dir().join(format!(
                "goby-search-test-{}-{}-{}",
                label,
                std::process::id(),
                n
            ));
            let _ = fs::remove_dir_all(&path);
            fs::create_dir_all(&path).expect("create temp dir");
            Self(path)
        }

        fn path(&self) -> &Path {
            &self.0
        }
    }

    impl Drop for TestTempDir {
        fn drop(&mut self) {
            let _ = fs::remove_dir_all(&self.0);
        }
    }

    #[test]
    fn format_version_mismatch_wipes_index_and_sync_seq_while_matching_preserves_docs() {
        let tmp = TestTempDir::new("format-ver");
        let dir = tmp.path();
        let ver_path = dir.join(FORMAT_VERSION_FILE);
        let seq_path = dir.join("sync.seq");

        // 1. Fresh open writes INDEX_FORMAT_VERSION and indexes a doc.
        {
            let (reader, mut writer) = open_engine(Some(dir), 16).expect("fresh open");
            assert_eq!(
                fs::read_to_string(&ver_path).expect("read format.ver").trim(),
                INDEX_FORMAT_VERSION.to_string()
            );
            writer
                .upsert_batch(&[make_doc(1, "Alpha")], true)
                .expect("upsert");
            assert_eq!(reader.stats().0, 1);
            writer.release_idle_writer().expect("release writer 1");
            fs::write(&seq_path, "100:50\n").expect("write sync.seq");
        }

        // 2. Reopen with matching format.ver preserves existing docs and sync.seq.
        {
            let (reader, _writer) = open_engine(Some(dir), 16).expect("matching reopen");
            assert_eq!(reader.stats().0, 1);
            assert!(seq_path.exists(), "sync.seq must be preserved on matching format.ver");
        }

        // 3. Reopen with older format.ver wipes stale docs and sync.seq, then writes current version.
        fs::write(&ver_path, "1\n").expect("write old format.ver");
        {
            let (reader, mut writer) = open_engine(Some(dir), 16).expect("older ver reopen");
            assert_eq!(reader.stats().0, 0, "stale docs must be wiped on version mismatch");
            assert!(!seq_path.exists(), "sync.seq must be wiped on version mismatch");
            assert_eq!(
                fs::read_to_string(&ver_path).expect("read rewritten format.ver").trim(),
                INDEX_FORMAT_VERSION.to_string()
            );
            writer
                .upsert_batch(&[make_doc(2, "Beta")], true)
                .expect("upsert beta");
            assert_eq!(reader.stats().0, 1);
            writer.release_idle_writer().expect("release writer 2");
            fs::write(&seq_path, "101:51\n").expect("write sync.seq 2");
        }

        // 4. Reopen with missing format.ver also wipes stale docs and sync.seq.
        fs::remove_file(&ver_path).expect("remove format.ver");
        {
            let (reader, _writer) = open_engine(Some(dir), 16).expect("missing ver reopen");
            assert_eq!(reader.stats().0, 0, "stale docs must be wiped when format.ver is missing");
            assert!(!seq_path.exists(), "sync.seq must be wiped when format.ver is missing");
            assert_eq!(
                fs::read_to_string(&ver_path).expect("read recreated format.ver").trim(),
                INDEX_FORMAT_VERSION.to_string()
            );
        }
    }

    #[test]
    fn name_starts_with_supports_ascii_multichar_unicode_and_hash() {
        let (reader, mut writer) = open_engine(None, 16).expect("open_engine");
        writer
            .upsert_batch(
                &[
                    make_doc(1, "Star Wars"),
                    make_doc(2, "Star Trek"),
                    make_doc(3, "Spider-Man"),
                    make_doc(4, "星际穿越"),
                ],
                true,
            )
            .expect("seg1");
        writer
            .upsert_batch(
                &[
                    make_doc(5, "星之卡比"),
                    make_doc(6, "École de la Vie"),
                    make_doc(7, "2001: A Space Odyssey"),
                    make_doc(8, "[Rec]"),
                ],
                true,
            )
            .expect("seg2");

        // Single ASCII letter "s" matches all S-titles.
        let mut req = base_grid_req("sort_title");
        req.name_starts_with = "s".to_string();
        let (ids_s, _, total_s) = reader.query_grid(&req).expect("s");
        assert_eq!(total_s, 3);
        assert_eq!(ids_s, vec![3, 2, 1]);

        // Multi-char ASCII prefix "star" (case-insensitive) excludes "Spider-Man".
        req.name_starts_with = "STAR".to_string();
        let (ids_star, _, total_star) = reader.query_grid(&req).expect("star");
        assert_eq!(total_star, 2);
        assert_eq!(ids_star, vec![2, 1]);

        // Multi-char prefix also works when sorting by a non-title field (added_at).
        let mut req_added = base_grid_req("added_at");
        req_added.name_starts_with = "star".to_string();
        let (ids_star_added, _, total_star_added) = reader.query_grid(&req_added).expect("star added_at");
        assert_eq!(total_star_added, 2);
        assert_eq!(ids_star_added, vec![1, 2]);

        // CJK single-char and multi-char prefixes.
        req.name_starts_with = "星".to_string();
        let (ids_cjk1, _, total_cjk1) = reader.query_grid(&req).expect("cjk1");
        assert_eq!(total_cjk1, 2);
        assert_eq!(ids_cjk1, vec![5, 4]);

        req.name_starts_with = "星际".to_string();
        let (ids_cjk2, _, total_cjk2) = reader.query_grid(&req).expect("cjk2");
        assert_eq!(total_cjk2, 1);
        assert_eq!(ids_cjk2, vec![4]);

        // Accented Latin prefix (both lowercase and uppercase).
        req.name_starts_with = "é".to_string();
        let (ids_acc, _, total_acc) = reader.query_grid(&req).expect("accent lower");
        assert_eq!(total_acc, 1);
        assert_eq!(ids_acc, vec![6]);

        req.name_starts_with = "É".to_string();
        let (ids_acc_upper, _, total_acc_upper) = reader.query_grid(&req).expect("accent upper");
        assert_eq!(total_acc_upper, 1);
        assert_eq!(ids_acc_upper, vec![6]);

        // "#" matches strictly non-alphabetic titles ("2001...", "[Rec]") and NOT CJK/accented titles.
        req.name_starts_with = "#".to_string();
        let (ids_hash, _, total_hash) = reader.query_grid(&req).expect("hash");
        assert_eq!(total_hash, 2);
        assert_eq!(ids_hash, vec![7, 8]);
    }

    #[test]
    fn community_rating_nulls_last_in_asc_and_desc_and_clamps_summary() {
        let (reader, mut writer) = open_engine(None, 16).expect("open_engine");

        let mut rated_high = make_doc(1, "High");
        rated_high.community_rating = 8.0;

        let mut unrated_a = make_doc(2, "Unrated A");
        unrated_a.community_rating = -1.0;

        let mut rated_low = make_doc(3, "Low");
        rated_low.community_rating = 2.5;

        let mut rated_zero = make_doc(4, "Zero");
        rated_zero.community_rating = 0.0;

        let mut unrated_b = make_doc(5, "Unrated B");
        unrated_b.community_rating = -1.0;

        // Split across two segments to verify both single-segment and cross-segment ordering.
        writer
            .upsert_batch(&[rated_high, unrated_a, rated_zero], true)
            .expect("seg1");
        writer
            .upsert_batch(&[rated_low, unrated_b], true)
            .expect("seg2");

        let mut req = base_grid_req("community_rating");
        req.desc = false;
        let (ids_asc, sums_asc, total_asc) = reader.query_grid(&req).expect("asc");
        assert_eq!(total_asc, 5);
        // ASC NULLS LAST: [0.0 (4), 2.5 (3), 8.0 (1), NULL (2), NULL (5)]
        assert_eq!(ids_asc, vec![4, 3, 1, 2, 5]);
        assert_eq!(sums_asc[3].id, 2);
        assert_eq!(sums_asc[3].community_rating, 0.0, "unrated summary must clamp sentinel to 0.0");
        assert_eq!(sums_asc[4].id, 5);
        assert_eq!(sums_asc[4].community_rating, 0.0, "unrated summary must clamp sentinel to 0.0");

        req.desc = true;
        let (ids_desc, sums_desc, total_desc) = reader.query_grid(&req).expect("desc");
        assert_eq!(total_desc, 5);
        // DESC NULLS LAST: [8.0 (1), 2.5 (3), 0.0 (4), NULL (5), NULL (2)]
        assert_eq!(ids_desc, vec![1, 3, 4, 5, 2]);
        assert_eq!(sums_desc[3].community_rating, 0.0);
        assert_eq!(sums_desc[4].community_rating, 0.0);
    }
}
