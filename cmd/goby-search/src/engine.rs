use std::cmp::Ordering;
use std::collections::HashSet;
use std::fs;
use std::io::{self, Write};
use std::ops::Bound;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, AtomicI64, Ordering as AtomicOrdering};
use std::sync::{Arc, RwLock};
use std::thread;

use tantivy::collector::TopDocs;
use tantivy::directory::MmapDirectory;
use tantivy::query::{
    BooleanQuery, BoostQuery, Occur, Query, RangeQuery, TermQuery, TermSetQuery,
};
use tantivy::schema::{
    Field, IndexRecordOption, NumericOptions, Schema, TextFieldIndexing, TextOptions, STRING,
};
use tantivy::{Index, IndexReader, IndexWriter, ReloadPolicy, TantivyDocument, Term};

use crate::tokenizer::{
    extract_cjk_bigrams_folded, extract_fold_tokens_folded, fold_text, CjkBigramTokenizer,
    EdgePrefixTokenizer, FoldTokenizer, TOKENIZER_CJK_BIGRAM, TOKENIZER_EDGE_PREFIX,
    TOKENIZER_FOLD,
};
use crate::wire::{AccessFilter, SearchDocument, SearchRequest, SCHEMA_VERSION};

const DEFAULT_WRITER_HEAP_BYTES: usize = 16 * 1024 * 1024;
const BULK_WRITER_MIN_HEAP_BYTES: usize = 64 * 1024 * 1024;
const BULK_WRITER_MAX_THREADS: usize = 4;
const MAX_PREFIX_QUERY_CHARS: usize = 12;
const META_FILE_NAME: &str = "goby_search_meta.json";

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct IndexMeta {
    schema_version: u32,
    last_indexed_at_ms: i64,
    ready: bool,
}

impl IndexMeta {
    fn empty() -> Self {
        Self {
            schema_version: SCHEMA_VERSION,
            last_indexed_at_ms: 0,
            ready: false,
        }
    }
}

fn parse_meta_json(raw: &str) -> Option<IndexMeta> {
    let trimmed = raw.trim();
    let inner = trimmed.strip_prefix('{')?.strip_suffix('}')?;
    let mut schema_version: Option<u32> = None;
    let mut last_indexed_at_ms: Option<i64> = None;
    let mut ready: Option<bool> = None;

    for pair in inner.split(',') {
        let pair = pair.trim();
        if pair.is_empty() {
            continue;
        }
        let (k, v) = pair.split_once(':')?;
        let key = k.trim().strip_prefix('"')?.strip_suffix('"')?;
        let val = v.trim();
        match key {
            "schema_version" => schema_version = Some(val.parse::<u32>().ok()?),
            "last_indexed_at_ms" => last_indexed_at_ms = Some(val.parse::<i64>().ok()?),
            "ready" => {
                ready = Some(match val {
                    "true" => true,
                    "false" => false,
                    _ => return None,
                });
            }
            _ => {}
        }
    }
    Some(IndexMeta {
        schema_version: schema_version?,
        last_indexed_at_ms: last_indexed_at_ms?.max(0),
        ready: ready?,
    })
}

fn read_meta(dir: &Path) -> Option<IndexMeta> {
    let raw = fs::read_to_string(dir.join(META_FILE_NAME)).ok()?;
    parse_meta_json(&raw)
}

fn write_meta_atomic(dir: &Path, meta: IndexMeta) -> io::Result<()> {
    let path = dir.join(META_FILE_NAME);
    let tmp_path = dir.join(format!("{META_FILE_NAME}.tmp"));
    let body = format!(
        "{{\"schema_version\":{},\"last_indexed_at_ms\":{},\"ready\":{}}}\n",
        meta.schema_version,
        meta.last_indexed_at_ms.max(0),
        if meta.ready { "true" } else { "false" }
    );
    let mut file = fs::File::create(&tmp_path)?;
    file.write_all(body.as_bytes())?;
    file.sync_all()?;
    drop(file);
    fs::rename(&tmp_path, &path)?;
    Ok(())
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

fn create_fresh_disk_index(dir: &Path, schema: Schema) -> tantivy::Result<Index> {
    wipe_dir_contents(dir)?;
    fs::create_dir_all(dir)?;
    let mmap = MmapDirectory::open(dir)?;
    let index = Index::open_or_create(mmap, schema)?;
    write_meta_atomic(dir, IndexMeta::empty())?;
    Ok(index)
}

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
    pub parental_rating: Field,
    pub tags: Field,
    pub title: Field,
    pub original_title: Field,
    pub title_prefix: Field,
    pub title_cjk: Field,
    pub search_extra: Field,
    pub search_extra_cjk: Field,
}

/// Shared concurrent Tantivy reader for pure full-text / CJK / prefix matching.
pub struct SearchReader {
    reader: RwLock<IndexReader>,
    fields: Fields,
    last_indexed_at_ms: AtomicI64,
    ready: AtomicBool,
}

/// Dedicated single-thread writer handle that lazily opens IndexWriter on the
/// first mutation and drops it after an idle window (or immediately after bulk
/// rebuild commit) so read-only / idle nodes hold zero writer arena memory.
pub struct SearchWriter {
    index: Index,
    index_dir: Option<PathBuf>,
    schema: Schema,
    writer_heap_bytes: usize,
    writer: Option<IndexWriter>,
    writer_is_bulk: bool,
    dirty: bool,
    reader: Arc<SearchReader>,
    fields: Fields,
}

/// Opens a disk-backed mmap Tantivy index when `index_dir` is provided, or an
/// ephemeral in-RAM index when `index_dir` is `None`.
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
    let (index, reader, meta) = match index_dir {
        Some(dir) => {
            fs::create_dir_all(dir)?;
            let existing = read_meta(dir).filter(|m| m.schema_version == SCHEMA_VERSION);
            let reopened = existing.and_then(|meta| {
                let mmap = MmapDirectory::open(dir).ok()?;
                let idx = Index::open(mmap).ok()?;
                if idx.schema() != schema {
                    return None;
                }
                register_tokenizers(&idx);
                let rdr = idx
                    .reader_builder()
                    .reload_policy(ReloadPolicy::Manual)
                    .try_into()
                    .ok()?;
                Some((idx, rdr, meta))
            });
            match reopened {
                Some(ok) => ok,
                None => {
                    let idx = create_fresh_disk_index(dir, schema.clone())?;
                    register_tokenizers(&idx);
                    let rdr = idx
                        .reader_builder()
                        .reload_policy(ReloadPolicy::Manual)
                        .try_into()?;
                    (idx, rdr, IndexMeta::empty())
                }
            }
        }
        None => {
            let idx = Index::create_in_ram(schema.clone());
            register_tokenizers(&idx);
            let rdr = idx
                .reader_builder()
                .reload_policy(ReloadPolicy::Manual)
                .try_into()?;
            (idx, rdr, IndexMeta::empty())
        }
    };
    let shared_reader = Arc::new(SearchReader {
        reader: RwLock::new(reader),
        fields,
        last_indexed_at_ms: AtomicI64::new(meta.last_indexed_at_ms),
        ready: AtomicBool::new(meta.ready),
    });
    let search_writer = SearchWriter {
        index,
        index_dir: index_dir.map(Path::to_path_buf),
        schema,
        writer_heap_bytes: heap,
        writer: None,
        writer_is_bulk: false,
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

    fn ensure_writer(&mut self, bulk: bool) -> tantivy::Result<&mut IndexWriter> {
        if self.writer.is_some() && bulk && !self.writer_is_bulk {
            // Upgrade lean writer to multi-thread bulk rebuild writer cleanly.
            self.release_idle_writer()?;
        }
        if self.writer.is_none() {
            let w = if bulk {
                let threads = thread::available_parallelism()
                    .map(|n| n.get().clamp(1, BULK_WRITER_MAX_THREADS))
                    .unwrap_or(2);
                let heap = self
                    .writer_heap_bytes
                    .max(BULK_WRITER_MIN_HEAP_BYTES)
                    .max(threads * DEFAULT_WRITER_HEAP_BYTES);
                self.index.writer_with_num_threads(threads, heap)?
            } else {
                // Single writer thread ensures background indexing never contends with live playback CPU.
                self.index.writer_with_num_threads(1, self.writer_heap_bytes)?
            };
            self.writer = Some(w);
            self.writer_is_bulk = bulk;
        }
        Ok(self.writer.as_mut().expect("writer initialized"))
    }

    pub fn release_idle_writer(&mut self) -> tantivy::Result<bool> {
        if let Some(mut writer) = self.writer.take() {
            self.writer_is_bulk = false;
            if self.dirty {
                writer.commit()?;
                self.dirty = false;
                self.reader.reload()?;
            }
            let _ = writer.wait_merging_threads();
            trim_glibc_heap();
            return Ok(true);
        }
        self.writer_is_bulk = false;
        Ok(false)
    }

    pub fn reset(&mut self) -> tantivy::Result<()> {
        let (docs, _) = self.reader.stats();
        let (wm, ready) = self.reader.watermark();
        if self.writer.is_none() && docs == 0 && wm == 0 && !ready {
            return Ok(());
        }
        if let Some(writer) = self.writer.take() {
            self.writer_is_bulk = false;
            self.dirty = false;
            let _ = writer.wait_merging_threads();
            trim_glibc_heap();
        }
        let new_index = match self.index_dir {
            Some(ref dir) => create_fresh_disk_index(dir, self.schema.clone())?,
            None => Index::create_in_ram(self.schema.clone()),
        };
        register_tokenizers(&new_index);
        let new_reader = new_index
            .reader_builder()
            .reload_policy(ReloadPolicy::Manual)
            .try_into()?;
        self.index = new_index;
        self.dirty = false;
        self.writer_is_bulk = false;
        self.reader.replace_reader(new_reader);
        self.reader.set_watermark(0, false);
        Ok(())
    }

    /// Fast non-deleting batch insert for cold rebuilds after Reset().
    /// Skips per-doc delete_term tombstones and uses the multi-thread bulk writer heap.
    pub fn insert_batch(&mut self, docs: &[SearchDocument], commit: bool) -> tantivy::Result<()> {
        if docs.iter().any(|d| d.item_id > 0) {
            let fields = self.fields;
            let w = self.ensure_writer(true)?;
            for doc in docs {
                if doc.item_id <= 0 {
                    continue;
                }
                w.add_document(to_tantivy_doc(fields, doc))?;
            }
            self.dirty = true;
        }
        if commit {
            self.commit()?;
        }
        Ok(())
    }

    pub fn upsert_batch(&mut self, docs: &[SearchDocument], commit: bool) -> tantivy::Result<()> {
        if docs.iter().any(|d| d.item_id > 0) {
            let fields = self.fields;
            let w = self.ensure_writer(false)?;
            for doc in docs {
                if doc.item_id <= 0 {
                    continue;
                }
                let id_term = Term::from_field_i64(fields.item_id, doc.item_id);
                w.delete_term(id_term);
                w.add_document(to_tantivy_doc(fields, doc))?;
            }
            self.dirty = true;
        }
        if commit {
            self.commit()?;
        }
        Ok(())
    }

    pub fn delete_items(&mut self, item_ids: &[i64], commit: bool) -> tantivy::Result<()> {
        if item_ids.iter().any(|&id| id > 0) {
            let fields = self.fields;
            let w = self.ensure_writer(false)?;
            for &id in item_ids {
                if id > 0 {
                    w.delete_term(Term::from_field_i64(fields.item_id, id));
                }
            }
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
            let w = self.ensure_writer(false)?;
            w.delete_term(Term::from_field_i64(fields.library_id, library_id));
            self.dirty = true;
        }
        if commit {
            self.commit()?;
        }
        Ok(())
    }

    pub fn commit(&mut self) -> tantivy::Result<()> {
        if let Some(ref mut w) = self.writer {
            if self.dirty {
                w.commit()?;
                self.dirty = false;
            }
        }
        self.reader.reload()?;
        if self.writer_is_bulk {
            // Immediately drop the bulk rebuild writer arena once committed.
            self.release_idle_writer()?;
        }
        Ok(())
    }

    pub fn set_watermark(
        &mut self,
        last_indexed_at_ms: i64,
        ready: bool,
        commit: bool,
    ) -> tantivy::Result<()> {
        if commit {
            self.commit()?;
        }
        let ts = last_indexed_at_ms.max(0);
        if let Some(ref dir) = self.index_dir {
            write_meta_atomic(
                dir,
                IndexMeta {
                    schema_version: SCHEMA_VERSION,
                    last_indexed_at_ms: ts,
                    ready,
                },
            )?;
        }
        self.reader.set_watermark(ts, ready);
        Ok(())
    }
}

impl SearchReader {
    fn reload(&self) -> tantivy::Result<()> {
        let guard = self.reader.read().unwrap_or_else(|e| e.into_inner());
        guard.reload()
    }

    fn replace_reader(&self, new_reader: IndexReader) {
        let mut guard = self.reader.write().unwrap_or_else(|e| e.into_inner());
        *guard = new_reader;
    }

    pub fn watermark(&self) -> (i64, bool) {
        (
            self.last_indexed_at_ms.load(AtomicOrdering::Acquire),
            self.ready.load(AtomicOrdering::Acquire),
        )
    }

    fn set_watermark(&self, last_indexed_at_ms: i64, ready: bool) {
        self.last_indexed_at_ms
            .store(last_indexed_at_ms.max(0), AtomicOrdering::Release);
        self.ready.store(ready, AtomicOrdering::Release);
    }

    pub fn stats(&self) -> (u64, usize) {
        let searcher = {
            let guard = self.reader.read().unwrap_or_else(|e| e.into_inner());
            guard.searcher()
        };
        (searcher.num_docs(), searcher.segment_readers().len())
    }

    pub fn search(&self, req: &SearchRequest) -> tantivy::Result<Vec<i64>> {
        let limit = req.limit.clamp(1, 200);
        let q_folded = fold_text(&req.q);
        let q_trimmed = q_folded.trim();
        if q_trimmed.is_empty() {
            return Ok(Vec::new());
        }

        let mut must_clauses: Vec<(Occur, Box<dyn Query>)> = Vec::new();
        if !append_access_clauses(&mut must_clauses, self.fields, &req.access) {
            return Ok(Vec::new());
        }
        if !req.kinds.is_empty() {
            let kind_terms: Vec<Term> = req
                .kinds
                .iter()
                .map(|k| k.trim().to_ascii_lowercase())
                .filter(|k| !k.is_empty())
                .map(|k| Term::from_field_text(self.fields.kind, &k))
                .collect();
            if !kind_terms.is_empty() {
                must_clauses.push((Occur::Must, Box::new(TermSetQuery::new(kind_terms))));
            }
        }

        let mut should_clauses: Vec<(Occur, Box<dyn Query>)> = Vec::new();

        // 1. Leading prefix boost (mirrors COLLATE "C" prefix priority).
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

        // 2. CJK bigram query across titles (3.0) and entities/genres/tags (1.5).
        let cjk_bigrams = extract_cjk_bigrams_folded(q_trimmed);
        if !cjk_bigrams.is_empty() {
            let build_cjk_and = |field: Field, boost: f32| -> Box<dyn Query> {
                let cjk_sub: Vec<(Occur, Box<dyn Query>)> = cjk_bigrams
                    .iter()
                    .map(|bg| {
                        let t = Term::from_field_text(field, bg);
                        (
                            Occur::Must,
                            Box::new(TermQuery::new(t, IndexRecordOption::Basic)) as Box<dyn Query>,
                        )
                    })
                    .collect();
                Box::new(BoostQuery::new(Box::new(BooleanQuery::new(cjk_sub)), boost))
            };
            should_clauses.push((Occur::Should, build_cjk_and(self.fields.title_cjk, 3.0)));
            should_clauses.push((
                Occur::Should,
                build_cjk_and(self.fields.search_extra_cjk, 1.5),
            ));
        }

        // 3. Folded word tokens across title (3.0), original_title (2.0), and search_extra (1.0),
        // plus multi-word type-ahead prefix matching (e.g. "dark knigh" -> "The Dark Knight").
        let tokens = extract_fold_tokens_folded(q_trimmed);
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

            if tokens.len() >= 2 {
                let last_prefix: String = tokens[tokens.len() - 1]
                    .chars()
                    .take(MAX_PREFIX_QUERY_CHARS)
                    .collect();
                if !last_prefix.is_empty() {
                    let build_multi_prefix = |field: Field, boost: f32| -> Box<dyn Query> {
                        let mut subs: Vec<(Occur, Box<dyn Query>)> = tokens[..tokens.len() - 1]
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
                        let pt = Term::from_field_text(self.fields.title_prefix, &last_prefix);
                        subs.push((
                            Occur::Must,
                            Box::new(TermQuery::new(pt, IndexRecordOption::Basic)),
                        ));
                        Box::new(BoostQuery::new(Box::new(BooleanQuery::new(subs)), boost))
                    };
                    should_clauses.push((
                        Occur::Should,
                        build_multi_prefix(self.fields.title, 2.5),
                    ));
                    should_clauses.push((
                        Occur::Should,
                        build_multi_prefix(self.fields.original_title, 1.8),
                    ));
                }
            }
        }

        if should_clauses.is_empty() {
            return Ok(Vec::new());
        }

        must_clauses.push((Occur::Must, Box::new(BooleanQuery::new(should_clauses))));
        let final_query = BooleanQuery::new(must_clauses);

        let searcher = {
            let guard = self.reader.read().unwrap_or_else(|e| e.into_inner());
            guard.searcher()
        };
        let top_docs = searcher.search(&final_query, &TopDocs::with_limit(limit))?;

        // Read item_id directly from the columnar fast field (zero doc-store decompression).
        let mut ranked: Vec<(f32, i64)> = Vec::with_capacity(top_docs.len());
        for (score, addr) in top_docs {
            let seg = searcher.segment_reader(addr.segment_ord);
            let id_col = seg.fast_fields().i64("item_id")?;
            if let Some(id) = id_col.first(addr.doc_id) {
                if id > 0 {
                    ranked.push((score, id));
                }
            }
        }
        ranked.sort_unstable_by(|a, b| {
            b.0.partial_cmp(&a.0)
                .unwrap_or(Ordering::Equal)
                .then_with(|| a.1.cmp(&b.1))
        });

        let mut seen = HashSet::with_capacity(ranked.len());
        let mut ids = Vec::with_capacity(ranked.len().min(limit));
        for (_, id) in ranked {
            if seen.insert(id) {
                ids.push(id);
                if ids.len() >= limit {
                    break;
                }
            }
        }
        Ok(ids)
    }
}

fn to_tantivy_doc(fields: Fields, d: &SearchDocument) -> TantivyDocument {
    let mut doc = TantivyDocument::new();
    doc.add_i64(fields.item_id, d.item_id);
    doc.add_i64(fields.library_id, d.library_id);
    doc.add_text(fields.kind, d.kind.trim().to_ascii_lowercase());
    doc.add_i64(fields.parental_rating, d.parental_rating as i64);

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
    for g in &d.genres {
        let norm = g.trim().to_lowercase();
        if !norm.is_empty() {
            extra_parts.push(norm);
        }
    }
    for t in &d.tags {
        let norm = fold_text(t);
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
        let joined = extra_parts.join(" ");
        doc.add_text(fields.search_extra, &joined);
        doc.add_text(fields.search_extra_cjk, &joined);
    }
    doc
}

fn build_schema() -> (Schema, Fields) {
    let mut sb = Schema::builder();

    let item_id = sb.add_i64_field(
        "item_id",
        NumericOptions::default().set_indexed().set_fast(),
    );
    let library_id = sb.add_i64_field("library_id", NumericOptions::default().set_indexed());
    let kind = sb.add_text_field("kind", STRING);
    let parental_rating = sb.add_i64_field(
        "parental_rating",
        NumericOptions::default().set_indexed().set_fast(),
    );
    let tags = sb.add_text_field("tags", STRING);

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
    let title_cjk = sb.add_text_field("title_cjk", cjk_opts.clone());
    let search_extra = sb.add_text_field("search_extra", fold_opts);
    let search_extra_cjk = sb.add_text_field("search_extra_cjk", cjk_opts);

    let fields = Fields {
        item_id,
        library_id,
        kind,
        parental_rating,
        tags,
        title,
        original_title,
        title_prefix,
        title_cjk,
        search_extra,
        search_extra_cjk,
    };
    (sb.build(), fields)
}

fn register_tokenizers(index: &Index) {
    let mgr = index.tokenizers();
    mgr.register(TOKENIZER_FOLD, FoldTokenizer);
    mgr.register(TOKENIZER_CJK_BIGRAM, CjkBigramTokenizer);
    mgr.register(TOKENIZER_EDGE_PREFIX, EdgePrefixTokenizer);
}

fn append_access_clauses(
    clauses: &mut Vec<(Occur, Box<dyn Query>)>,
    fields: Fields,
    access: &AccessFilter,
) -> bool {
    if !access.all_libraries {
        if access.allowed_library_ids.is_empty() {
            return false;
        }
        let terms: Vec<Term> = access
            .allowed_library_ids
            .iter()
            .map(|&id| Term::from_field_i64(fields.library_id, id))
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
            .map(|t| fold_text(t))
            .filter(|t| !t.is_empty())
            .map(|t| Term::from_field_text(fields.tags, &t))
            .collect();
        if !terms.is_empty() {
            clauses.push((Occur::MustNot, Box::new(TermSetQuery::new(terms))));
        }
    }

    true
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::wire::{AccessFilter, SearchDocument, SearchRequest};

    fn make_doc(item_id: i64, title: &str) -> SearchDocument {
        SearchDocument {
            item_id,
            library_id: 1,
            kind: "movie".to_string(),
            title: title.to_string(),
            original_title: String::new(),
            parental_rating: 0,
            genres: vec![],
            tags: vec![],
            entity_names: vec![],
        }
    }

    fn open_search(q: &str) -> SearchRequest {
        SearchRequest {
            q: q.to_string(),
            access: AccessFilter {
                all_libraries: true,
                ..Default::default()
            },
            kinds: vec![],
            limit: 20,
        }
    }

    #[test]
    fn search_word_level_edge_prefixes_cjk_and_accented_latin() {
        let (reader, mut writer) = open_engine(None, 16).expect("open_engine");
        let mut titan = make_doc(13, "进击的巨人 最终季");
        titan.original_title = "進撃の巨人".to_string();
        let mut spirited = make_doc(14, "千与千寻");
        spirited.original_title = "千と千尋の神隠し".to_string();

        writer
            .upsert_batch(
                &[
                    make_doc(10, "The Matrix"),
                    make_doc(11, "The Dark Knight"),
                    make_doc(12, "Café Amélie"),
                    titan,
                    spirited,
                ],
                true,
            )
            .expect("index");

        assert_eq!(reader.search(&open_search("matr")).expect("matr"), vec![10]);
        assert_eq!(reader.search(&open_search("knigh")).expect("knigh"), vec![11]);
        assert_eq!(reader.search(&open_search("café")).expect("cafe"), vec![12]);
        assert_eq!(reader.search(&open_search("巨人")).expect("cjk"), vec![13]);
        assert_eq!(reader.search(&open_search("神隠")).expect("jp orig"), vec![14]);
        assert!(reader.search(&open_search("   ")).expect("empty").is_empty());
    }

    #[test]
    fn search_matches_entity_names_genres_tags_and_ranks_title_above_extra() {
        let (reader, mut writer) = open_engine(None, 16).expect("open_engine");
        let mut direct_title = make_doc(1, "Christopher Nolan Anthology");
        direct_title.genres = vec!["documentary".into()];

        let mut actor_doc = make_doc(2, "Inception");
        actor_doc.genres = vec!["sci-fi".into(), "thriller".into()];
        actor_doc.tags = vec!["imax".into()];
        actor_doc.entity_names = vec!["Christopher Nolan".into(), "Leonardo DiCaprio".into()];

        writer
            .upsert_batch(&[direct_title, actor_doc], true)
            .expect("index");

        // Title match (boost 3.0 + prefix boost 5.0) outranks search_extra match (boost 1.0).
        let nolan_ids = reader.search(&open_search("Christopher Nolan")).expect("nolan");
        assert_eq!(nolan_ids, vec![1, 2]);

        // Entity, genre, and tag lookups hit search_extra.
        assert_eq!(reader.search(&open_search("DiCaprio")).expect("actor"), vec![2]);
        assert_eq!(reader.search(&open_search("thriller")).expect("genre"), vec![2]);
        assert_eq!(reader.search(&open_search("imax")).expect("tag"), vec![2]);
    }

    #[test]
    fn search_enforces_rbac_libraries_parental_rating_blocked_tags_and_kinds() {
        let (reader, mut writer) = open_engine(None, 16).expect("open_engine");

        let mut lib1_kid = make_doc(1, "Alpha Adventure");
        lib1_kid.library_id = 1;
        lib1_kid.kind = "movie".into();
        lib1_kid.parental_rating = 7;

        let mut lib1_adult = make_doc(2, "Alpha Adult");
        lib1_adult.library_id = 1;
        lib1_adult.kind = "movie".into();
        lib1_adult.parental_rating = 18;
        lib1_adult.tags = vec!["NSFW".into()];

        let mut lib1_series = make_doc(3, "Alpha Chronicles");
        lib1_series.library_id = 1;
        lib1_series.kind = "series".into();
        lib1_series.parental_rating = 12;

        let mut lib2_movie = make_doc(4, "Alpha Foreign");
        lib2_movie.library_id = 2;
        lib2_movie.kind = "movie".into();
        lib2_movie.parental_rating = 7;

        writer
            .upsert_batch(&[lib1_kid, lib1_adult, lib1_series, lib2_movie], true)
            .expect("index");

        // Library restriction
        let lib1_only = SearchRequest {
            q: "Alpha".into(),
            access: AccessFilter {
                all_libraries: false,
                allowed_library_ids: vec![1],
                ..Default::default()
            },
            kinds: vec![],
            limit: 10,
        };
        let ids = reader.search(&lib1_only).expect("lib1");
        assert_eq!(ids.len(), 3);
        assert!(!ids.contains(&4));

        // Empty allowed_library_ids when all_libraries=false -> 0 results
        let no_libs = SearchRequest {
            q: "Alpha".into(),
            access: AccessFilter::default(),
            kinds: vec![],
            limit: 10,
        };
        assert!(reader.search(&no_libs).expect("no_libs").is_empty());

        // Max parental rating restriction
        let mut parental = lib1_only.clone();
        parental.access.max_parental_rating = Some(12);
        let ids = reader.search(&parental).expect("parental");
        assert_eq!(ids.len(), 2);
        assert!(!ids.contains(&2));

        // Blocked tag restriction (case-insensitive)
        let mut blocked = lib1_only.clone();
        blocked.access.blocked_tags = vec!["nsfw".into()];
        let ids = reader.search(&blocked).expect("blocked");
        assert_eq!(ids.len(), 2);
        assert!(!ids.contains(&2));

        // Kinds filter
        let mut series_only = lib1_only;
        series_only.kinds = vec!["series".into()];
        assert_eq!(reader.search(&series_only).expect("series"), vec![3]);
    }

    #[test]
    fn search_ties_break_deterministically_by_item_id() {
        let (reader, mut writer) = open_engine(None, 16).expect("open_engine");
        for id in [30, 10, 40, 20] {
            writer
                .upsert_batch(&[make_doc(id, "Identical")], true)
                .expect("index");
        }
        assert_eq!(
            reader.search(&open_search("identical")).expect("search"),
            vec![10, 20, 30, 40]
        );
    }

    #[test]
    fn upsert_delete_delete_library_reset_and_lazy_writer_lifecycle() {
        let (reader, mut writer) = open_engine(None, 16).expect("open_engine");
        assert!(!writer.has_writer(), "writer must not be allocated at startup");
        assert_eq!(reader.stats().0, 0);

        // No-op commit/reset/empty upsert must keep writer unallocated.
        writer.commit().expect("noop commit");
        writer.reset().expect("noop reset");
        writer.upsert_batch(&[], true).expect("empty upsert");
        assert!(!writer.has_writer(), "no-op writes must not allocate writer");

        // First mutation allocates writer lazily (uncommitted until release or commit).
        let mut lib2 = make_doc(3, "Alpha Lib2");
        lib2.library_id = 2;
        writer
            .upsert_batch(
                &[make_doc(1, "Alpha One"), make_doc(2, "Alpha Two"), lib2],
                false,
            )
            .expect("upsert");
        assert!(writer.has_writer());
        assert_eq!(reader.stats().0, 0);

        // Idle release commits dirty docs, reloads reader, and drops writer.
        assert!(writer.release_idle_writer().expect("release_idle_writer"));
        assert!(!writer.has_writer());
        assert!(!writer.release_idle_writer().expect("second release noop"));
        assert_eq!(reader.stats().0, 3);
        assert_eq!(reader.search(&open_search("Alpha")).expect("all").len(), 3);

        // Upsert replaces existing doc by item_id.
        writer
            .upsert_batch(&[make_doc(1, "Replacement Title")], true)
            .expect("replace");
        assert_eq!(reader.search(&open_search("Replacement")).expect("rep"), vec![1]);
        assert!(!reader.search(&open_search("Alpha")).expect("alpha").contains(&1));

        // Delete item & delete library.
        writer.delete_items(&[2], true).expect("delete_items");
        assert_eq!(reader.search(&open_search("Alpha")).expect("after del"), vec![3]);

        writer.delete_library(2, true).expect("delete_library");
        assert!(reader.search(&open_search("Alpha")).expect("after del lib").is_empty());
        assert_eq!(reader.stats().0, 1);

        // Reset wipes documents cleanly and releases the writer.
        writer.reset().expect("reset");
        assert_eq!(reader.stats().0, 0);
        assert_eq!(reader.watermark(), (0, false));
        assert!(!writer.has_writer());
    }

    #[test]
    fn item_id_field_is_fast_and_indexed_but_not_stored() {
        let (schema, fields) = build_schema();
        let entry = schema.get_field_entry(fields.item_id);
        assert!(entry.is_indexed(), "item_id must be indexed for delete_term");
        assert!(entry.is_fast(), "item_id must be a fast field for search extraction");
        assert!(!entry.is_stored(), "item_id must not be stored in the doc store");
    }

    #[test]
    fn multiword_prefix_cjk_entity_and_nfkc_tag_blocking() {
        let (reader, mut writer) = open_engine(None, 16).expect("open mem engine");
        let mut d1 = make_doc(1, "The Dark Knight");
        d1.entity_names = vec!["Christopher Nolan".to_string()];

        let mut d2 = make_doc(2, "千と千尋の神隠し");
        d2.entity_names = vec!["宫崎骏".to_string()];
        d2.tags = vec!["ＡＮＩＭＥ".to_string()]; // fullwidth ASCII

        let d3 = make_doc(3, "宫崎物语");

        writer.upsert_batch(&[d1, d2, d3], true).expect("upsert");

        let all_access = AccessFilter {
            all_libraries: true,
            allowed_library_ids: vec![],
            max_parental_rating: None,
            blocked_tags: vec![],
        };

        // Multi-word type-ahead prefix ("dark knigh") must match "The Dark Knight".
        let ids = reader
            .search(&SearchRequest {
                q: "dark knigh".to_string(),
                limit: 10,
                kinds: vec![],
                access: all_access.clone(),
            })
            .expect("multi-word prefix search");
        assert_eq!(ids, vec![1]);

        // Partial CJK query ("宫崎") must match both title ("宫崎物语", ranked first)
        // and actor/director ("宫崎骏" in entity_names).
        let cjk_ids = reader
            .search(&SearchRequest {
                q: "宫崎".to_string(),
                limit: 10,
                kinds: vec![],
                access: all_access.clone(),
            })
            .expect("partial cjk entity search");
        assert_eq!(cjk_ids, vec![3, 2]);

        // Blocking halfwidth "anime" must filter fullwidth "ＡＮＩＭＥ" tag via fold_text.
        let filtered_ids = reader
            .search(&SearchRequest {
                q: "宫崎".to_string(),
                limit: 10,
                kinds: vec![],
                access: AccessFilter {
                    all_libraries: true,
                    allowed_library_ids: vec![],
                    max_parental_rating: None,
                    blocked_tags: vec!["anime".to_string()],
                },
            })
            .expect("nfkc tag block search");
        assert_eq!(filtered_ids, vec![3]);
    }

    #[test]
    fn disk_mmap_persists_watermark_recovers_corrupt_and_releases_bulk_writer() {
        let dir = std::env::temp_dir().join(format!(
            "goby-search-mmap-test-{}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&dir);

        // 1. Fresh disk index starts unready with watermark 0; insert_batch + set_watermark commits & releases bulk writer.
        {
            let (reader, mut writer) = open_engine(Some(&dir), 16).expect("open fresh disk");
            assert_eq!(reader.watermark(), (0, false));
            writer
                .insert_batch(
                    &[make_doc(101, "Interstellar"), make_doc(102, "Inception")],
                    false,
                )
                .expect("insert_batch");
            assert!(writer.has_writer());
            assert!(writer.writer_is_bulk);

            writer
                .set_watermark(1_700_000_000_500, true, true)
                .expect("set_watermark");
            assert!(!writer.has_writer(), "bulk writer must be released on commit");
            assert_eq!(reader.stats().0, 2);
            assert_eq!(reader.watermark(), (1_700_000_000_500, true));
            assert_eq!(
                reader.search(&open_search("Interstellar")).expect("search"),
                vec![101]
            );
        }

        // 2. Reopen same directory restores watermark, ready flag, and searchable docs immediately.
        {
            let (reader, mut writer) = open_engine(Some(&dir), 16).expect("reopen disk");
            assert_eq!(reader.watermark(), (1_700_000_000_500, true));
            assert_eq!(reader.stats().0, 2);
            assert_eq!(
                reader.search(&open_search("Inception")).expect("search"),
                vec![102]
            );

            // Reset wipes disk index and resets watermark to (0, false).
            writer.reset().expect("reset disk");
            assert_eq!(reader.stats().0, 0);
            assert_eq!(reader.watermark(), (0, false));
        }

        // 3. Schema version mismatch or corrupt meta wipes cleanly.
        fs::write(
            dir.join(META_FILE_NAME),
            "{\"schema_version\":999,\"last_indexed_at_ms\":42,\"ready\":true}\n",
        )
        .expect("write mismatched meta");
        {
            let (reader, _writer) = open_engine(Some(&dir), 16).expect("reopen mismatch");
            assert_eq!(reader.watermark(), (0, false));
            assert_eq!(reader.stats().0, 0);
        }

        let _ = fs::remove_dir_all(&dir);
    }
}
