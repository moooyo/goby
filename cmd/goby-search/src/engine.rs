use std::cmp::Ordering;
use std::collections::{BinaryHeap, HashSet};
use std::fs;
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

const DEFAULT_WRITER_HEAP_BYTES: usize = 32 * 1024 * 1024;
const MAX_PREFIX_QUERY_CHARS: usize = 12;
const PREMIERE_DAY_MISSING: i64 = i64::MIN;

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

/// Lock-free concurrent read handle shared across worker threads via Arc.
pub struct SearchReader {
    reader: IndexReader,
    fields: Fields,
}

/// Dedicated single-thread writer handle owning IndexWriter so writes never block reads.
pub struct SearchWriter {
    writer: IndexWriter,
    reader: Arc<SearchReader>,
    fields: Fields,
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
            let mmap = MmapDirectory::open(dir)?;
            match Index::open_or_create(mmap, schema.clone()) {
                Ok(idx) => idx,
                Err(err) => {
                    if matches!(
                        err,
                        tantivy::TantivyError::SchemaError(_)
                            | tantivy::TantivyError::DataCorruption(_)
                            | tantivy::TantivyError::IncompatibleIndex(_)
                    ) {
                        // Clean-room schema upgrade or corrupted local index: wipe and recreate.
                        let _ = fs::remove_dir_all(dir);
                        fs::create_dir_all(dir)?;
                        let fresh = MmapDirectory::open(dir)?;
                        Index::create_in_dir(dir, schema)
                            .or_else(|_| Index::open_or_create(fresh, build_schema().0))?
                    } else {
                        // Preserve index on transient lock contention (LockFailure) or I/O errors.
                        return Err(err);
                    }
                }
            }
        }
        None => Index::create_in_ram(schema),
    };
    register_tokenizers(&index);
    let reader = index
        .reader_builder()
        .reload_policy(ReloadPolicy::Manual)
        .try_into()?;
    // Single writer thread ensures background indexing never contends with live playback CPU.
    let writer = index.writer_with_num_threads(1, heap)?;
    let shared_reader = Arc::new(SearchReader { reader, fields });
    let search_writer = SearchWriter {
        writer,
        reader: Arc::clone(&shared_reader),
        fields,
    };
    Ok((shared_reader, search_writer))
}

impl SearchWriter {
    pub fn reset(&mut self) -> tantivy::Result<()> {
        self.writer.delete_all_documents()?;
        self.writer.commit()?;
        self.reader.reader.reload()?;
        Ok(())
    }

    pub fn upsert_batch(&mut self, docs: &[SearchDocument], commit: bool) -> tantivy::Result<()> {
        for doc in docs {
            if doc.item_id <= 0 {
                continue;
            }
            let id_term = Term::from_field_u64(self.fields.item_id, doc.item_id as u64);
            self.writer.delete_term(id_term);
            self.writer.add_document(to_tantivy_doc(self.fields, doc))?;
        }
        if commit {
            self.commit()?;
        }
        Ok(())
    }

    pub fn delete_items(&mut self, item_ids: &[i64], commit: bool) -> tantivy::Result<()> {
        for &id in item_ids {
            if id > 0 {
                self.writer
                    .delete_term(Term::from_field_u64(self.fields.item_id, id as u64));
            }
        }
        if commit {
            self.commit()?;
        }
        Ok(())
    }

    pub fn delete_library(&mut self, library_id: i64, commit: bool) -> tantivy::Result<()> {
        if library_id > 0 {
            self.writer.delete_term(Term::from_field_u64(
                self.fields.library_id,
                library_id as u64,
            ));
        }
        if commit {
            self.commit()?;
        }
        Ok(())
    }

    pub fn commit(&mut self) -> tantivy::Result<()> {
        self.writer.commit()?;
        self.reader.reader.reload()?;
        Ok(())
    }
}

impl SearchReader {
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

        let mut scored: Vec<(Score, String, i64, DocAddress)> = Vec::with_capacity(top_docs.len());
        for (score, addr) in top_docs {
            let seg = searcher.segment_reader(addr.segment_ord);
            let item_id = read_u64_fast(seg, "item_id", addr.doc_id) as i64;
            let sort_key = read_bytes_fast(seg, "sort_title_key", addr.doc_id);
            scored.push((score, sort_key, item_id, addr));
        }
        scored.sort_by(|a, b| {
            b.0.partial_cmp(&a.0)
                .unwrap_or(Ordering::Equal)
                .then_with(|| a.1.cmp(&b.1))
                .then_with(|| a.2.cmp(&b.2))
        });

        let mut ids = Vec::with_capacity(scored.len().min(limit));
        let mut summaries = Vec::with_capacity(scored.len().min(limit));
        for (_, _, id, addr) in scored.into_iter().take(limit) {
            ids.push(id);
            if let Some(sum) = load_stored_summary(&searcher, self.fields.summary_json, addr) {
                summaries.push(sum);
            }
        }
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

        let mut clauses: Vec<(Occur, Box<dyn Query>)> = Vec::new();
        if !append_access_clauses(&mut clauses, self.fields, &req.access, &req.library_ids) {
            return Ok((Vec::new(), Vec::new(), 0));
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
        if !name_sw.is_empty() {
            let initial = name_initial_key(&name_sw);
            let t = Term::from_field_text(self.fields.name_initial, &initial);
            clauses.push((
                Occur::Must,
                Box::new(TermQuery::new(t, IndexRecordOption::Basic)),
            ));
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
        };

        let searcher = self.reader.searcher();
        let res = searcher.search(&query, &collector)?;
        let mut ids = Vec::with_capacity(res.hits.len());
        let mut summaries = Vec::with_capacity(res.hits.len());
        for (id, addr) in res.hits {
            ids.push(id);
            if let Some(sum) = load_stored_summary(&searcher, self.fields.summary_json, addr) {
                summaries.push(sum);
            }
        }
        Ok((ids, summaries, res.total))
    }
}

fn load_stored_summary(
    searcher: &Searcher,
    summary_field: Field,
    addr: DocAddress,
) -> Option<StoredSummary> {
    let doc: TantivyDocument = searcher.doc(addr).ok()?;
    let raw = doc.get_first(summary_field)?.as_bytes()?;
    serde_json::from_slice(raw).ok()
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

    let sort_src = if d.sort_title.trim().is_empty() {
        &d.title
    } else {
        &d.sort_title
    };
    let sort_key = sort_src.to_lowercase();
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
        Some(ch) if ch.is_ascii_alphabetic() => ch.to_ascii_lowercase().to_string(),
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

#[derive(Clone, Debug)]
enum SortVal {
    Str(String),
    Int(i64),
    NullableInt(Option<i64>),
    Float(f64),
}

#[derive(Clone, Debug)]
struct GridEntry {
    val: SortVal,
    item_id: i64,
    addr: DocAddress,
    desc: bool,
}

impl GridEntry {
    fn cmp_output(&self, other: &Self) -> Ordering {
        let ordered = match (&self.val, &other.val) {
            (SortVal::NullableInt(a), SortVal::NullableInt(b)) => match (a, b) {
                (Some(av), Some(bv)) => {
                    let c = av.cmp(bv);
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
                let primary = match (&self.val, &other.val) {
                    (SortVal::Str(a), SortVal::Str(b)) => a.cmp(b),
                    (SortVal::Int(a), SortVal::Int(b)) => a.cmp(b),
                    (SortVal::Float(a), SortVal::Float(b)) => a.total_cmp(b),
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

impl PartialEq for GridEntry {
    fn eq(&self, other: &Self) -> bool {
        self.cmp_output(other) == Ordering::Equal
    }
}
impl Eq for GridEntry {}

impl PartialOrd for GridEntry {
    fn partial_cmp(&self, other: &Self) -> Option<Ordering> {
        Some(self.cmp(other))
    }
}
impl Ord for GridEntry {
    fn cmp(&self, other: &Self) -> Ordering {
        self.cmp_output(other)
    }
}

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
}

#[derive(Clone, Copy, Debug)]
enum SegSortVal {
    Ord(Option<u64>),
    Int(i64),
    NullableInt(Option<i64>),
    Float(f64),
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
            _ => {
                let primary = match (self.val, other.val) {
                    (SegSortVal::Ord(a), SegSortVal::Ord(b)) => a.cmp(&b),
                    (SegSortVal::Int(a), SegSortVal::Int(b)) => a.cmp(&b),
                    (SegSortVal::Float(a), SegSortVal::Float(b)) => a.total_cmp(&b),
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

struct GridSegmentCollector {
    segment_ord: u32,
    sort_mode: SortMode,
    desc: bool,
    keep_k: usize,
    include_ids: Option<Arc<HashSet<i64>>>,
    exclude_ids: Option<Arc<HashSet<i64>>>,
    item_id_col: Option<tantivy::columnar::Column<u64>>,
    int_col: Option<tantivy::columnar::Column<i64>>,
    float_col: Option<tantivy::columnar::Column<f64>>,
    bytes_col: Option<tantivy::columnar::BytesColumn>,
    total: usize,
    heap: BinaryHeap<SegGridEntry>,
}

impl Collector for GridCollector {
    type Fruit = GridResult;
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
        let keep_k = self.offset.saturating_add(self.limit);
        Ok(GridSegmentCollector {
            segment_ord: segment_local_id,
            sort_mode: self.sort_mode,
            desc: self.desc,
            keep_k,
            include_ids: self.include_ids.clone(),
            exclude_ids: self.exclude_ids.clone(),
            item_id_col,
            int_col,
            float_col,
            bytes_col,
            total: 0,
            heap: BinaryHeap::with_capacity(keep_k.min(2048) + 1),
        })
    }

    fn requires_scoring(&self) -> bool {
        false
    }

    fn merge_fruits(
        &self,
        segment_fruits: Vec<(usize, Vec<GridEntry>)>,
    ) -> tantivy::Result<GridResult> {
        let keep_k = self.offset.saturating_add(self.limit);
        let mut total = 0usize;
        let mut merged: BinaryHeap<GridEntry> = BinaryHeap::with_capacity(keep_k.min(4096) + 1);
        for (seg_total, entries) in segment_fruits {
            total += seg_total;
            if keep_k == 0 {
                continue;
            }
            for e in entries {
                if merged.len() < keep_k {
                    merged.push(e);
                } else if let Some(worst) = merged.peek() {
                    if e.cmp_output(worst) == Ordering::Less {
                        merged.pop();
                        merged.push(e);
                    }
                }
            }
        }
        if self.limit == 0 || self.offset >= total {
            return Ok(GridResult {
                hits: Vec::new(),
                total,
            });
        }
        let mut sorted = merged.into_vec();
        sorted.sort_by(|a, b| a.cmp_output(b));
        let end = (self.offset + self.limit).min(sorted.len());
        let page = if self.offset < end {
            sorted[self.offset..end]
                .iter()
                .map(|e| (e.item_id, e.addr))
                .collect()
        } else {
            Vec::new()
        };
        Ok(GridResult { hits: page, total })
    }
}

impl SegmentCollector for GridSegmentCollector {
    type Fruit = (usize, Vec<GridEntry>);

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
                let v = self
                    .float_col
                    .as_ref()
                    .and_then(|c| c.first(doc))
                    .unwrap_or(0.0);
                SegSortVal::Float(v)
            }
        };

        let entry = SegGridEntry {
            val,
            item_id,
            doc,
            desc: self.desc,
        };
        if self.heap.len() < self.keep_k {
            self.heap.push(entry);
        } else if let Some(worst) = self.heap.peek() {
            if entry.cmp_output(worst) == Ordering::Less {
                self.heap.pop();
                self.heap.push(entry);
            }
        }
    }

    fn harvest(self) -> Self::Fruit {
        let mut buf = Vec::with_capacity(64);
        let mut out = Vec::with_capacity(self.heap.len());
        for e in self.heap.into_vec() {
            let val = match e.val {
                SegSortVal::Ord(ord_opt) => {
                    buf.clear();
                    if let (Some(ref bc), Some(ord)) = (&self.bytes_col, ord_opt) {
                        let _ = bc.ord_to_bytes(ord, &mut buf);
                    }
                    SortVal::Str(String::from_utf8_lossy(&buf).into_owned())
                }
                SegSortVal::Int(v) => SortVal::Int(v),
                SegSortVal::NullableInt(v) => SortVal::NullableInt(v),
                SegSortVal::Float(v) => SortVal::Float(v),
            };
            out.push(GridEntry {
                val,
                item_id: e.item_id,
                addr: DocAddress::new(self.segment_ord, e.doc),
                desc: e.desc,
            });
        }
        (self.total, out)
    }
}

fn read_u64_fast(seg: &SegmentReader, name: &str, doc: DocId) -> u64 {
    seg.fast_fields()
        .u64(name)
        .ok()
        .and_then(|c| c.first(doc))
        .unwrap_or(0)
}

fn read_bytes_fast(seg: &SegmentReader, name: &str, doc: DocId) -> String {
    let mut buf = Vec::new();
    if let Ok(Some(bc)) = seg.fast_fields().bytes(name) {
        if let Some(ord) = bc.ords().first(doc) {
            let _ = bc.ord_to_bytes(ord, &mut buf);
        }
    }
    String::from_utf8_lossy(&buf).into_owned()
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
}
