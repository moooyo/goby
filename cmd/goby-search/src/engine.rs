use std::cmp::Ordering;
use std::collections::HashSet;
use std::fs;
use std::io;
use std::ops::Bound;
use std::path::Path;
use std::sync::atomic::{AtomicI64, Ordering as AtomicOrdering};
use std::sync::Arc;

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
    extract_cjk_bigrams, extract_fold_tokens, fold_text, CjkBigramTokenizer, EdgePrefixTokenizer,
    FoldTokenizer, TOKENIZER_CJK_BIGRAM, TOKENIZER_EDGE_PREFIX, TOKENIZER_FOLD,
};
use crate::wire::{AccessFilter, SearchDocument, SearchRequest};

/// On-disk Tantivy index format version. Tracks Tantivy schema and tokenizer rules.
/// Bump whenever an incompatible indexing change requires wiping local segments
/// for a clean rebuild.
pub const INDEX_FORMAT_VERSION: u32 = 5;
const FORMAT_VERSION_FILE: &str = "format.ver";

const DEFAULT_WRITER_HEAP_BYTES: usize = 16 * 1024 * 1024;
const MAX_PREFIX_QUERY_CHARS: usize = 12;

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
    reader: IndexReader,
    fields: Fields,
    sync_watermark_ns: AtomicI64,
}

/// Dedicated single-thread writer handle that lazily opens IndexWriter on the
/// first mutation and drops it after an idle window so read-only / idle nodes
/// hold zero writer arena memory while keeping the mmap IndexReader hot.
pub struct SearchWriter {
    index: Index,
    writer_heap_bytes: usize,
    writer: Option<IndexWriter>,
    dirty: bool,
    last_watermark_ns: i64,
    reader: Arc<SearchReader>,
    fields: Fields,
}

fn parse_commit_watermark(payload: Option<&str>) -> i64 {
    payload
        .and_then(|s| s.trim().parse::<i64>().ok())
        .filter(|&v| v > 0)
        .unwrap_or(0)
}

fn commit_writer_with_watermark(
    writer: &mut IndexWriter,
    watermark_ns: i64,
) -> tantivy::Result<()> {
    let mut prepared = writer.prepare_commit()?;
    if watermark_ns > 0 {
        prepared.set_payload(&watermark_ns.to_string());
    }
    prepared.commit()?;
    Ok(())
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
    let initial_watermark = index
        .load_metas()
        .ok()
        .map(|m| parse_commit_watermark(m.payload.as_deref()))
        .unwrap_or(0);
    let reader = index
        .reader_builder()
        .reload_policy(ReloadPolicy::Manual)
        .try_into()?;
    let shared_reader = Arc::new(SearchReader {
        reader,
        fields,
        sync_watermark_ns: AtomicI64::new(initial_watermark),
    });
    let search_writer = SearchWriter {
        index,
        writer_heap_bytes: heap,
        writer: None,
        dirty: false,
        last_watermark_ns: initial_watermark,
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
                commit_writer_with_watermark(&mut writer, self.last_watermark_ns)?;
                self.dirty = false;
                self.reader.reload()?;
                self.reader.set_watermark_ns(self.last_watermark_ns);
            }
            let _ = writer.wait_merging_threads();
            trim_glibc_heap();
            return Ok(true);
        }
        Ok(false)
    }

    pub fn reset(&mut self) -> tantivy::Result<()> {
        let (docs, _, watermark) = self.reader.stats();
        if self.writer.is_none() && docs == 0 && watermark == 0 {
            return Ok(());
        }
        let w = self.ensure_writer()?;
        w.delete_all_documents()?;
        commit_writer_with_watermark(w, 0)?;
        self.dirty = false;
        self.last_watermark_ns = 0;
        self.reader.reload()?;
        self.reader.set_watermark_ns(0);
        Ok(())
    }

    pub fn upsert_batch(
        &mut self,
        docs: &[SearchDocument],
        commit: bool,
        watermark_ns: Option<i64>,
    ) -> tantivy::Result<()> {
        if docs.iter().any(|d| d.item_id > 0) {
            let fields = self.fields;
            let w = self.ensure_writer()?;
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
            self.commit(watermark_ns)?;
        }
        Ok(())
    }

    pub fn delete_items(
        &mut self,
        item_ids: &[i64],
        commit: bool,
        watermark_ns: Option<i64>,
    ) -> tantivy::Result<()> {
        if item_ids.iter().any(|&id| id > 0) {
            let fields = self.fields;
            let w = self.ensure_writer()?;
            for &id in item_ids {
                if id > 0 {
                    w.delete_term(Term::from_field_i64(fields.item_id, id));
                }
            }
            self.dirty = true;
        }
        if commit {
            self.commit(watermark_ns)?;
        }
        Ok(())
    }

    pub fn delete_library(
        &mut self,
        library_id: i64,
        commit: bool,
        watermark_ns: Option<i64>,
    ) -> tantivy::Result<()> {
        if library_id > 0 {
            let fields = self.fields;
            let w = self.ensure_writer()?;
            w.delete_term(Term::from_field_i64(fields.library_id, library_id));
            self.dirty = true;
        }
        if commit {
            self.commit(watermark_ns)?;
        }
        Ok(())
    }

    pub fn commit(&mut self, watermark_ns: Option<i64>) -> tantivy::Result<()> {
        let next_watermark = match watermark_ns {
            Some(ts) if ts > 0 => ts,
            _ => self.last_watermark_ns,
        };
        let watermark_changed = next_watermark != self.last_watermark_ns;

        if self.writer.is_some() || watermark_changed {
            let w = self.ensure_writer()?;
            commit_writer_with_watermark(w, next_watermark)?;
            self.dirty = false;
            self.last_watermark_ns = next_watermark;
        }
        self.reader.reload()?;
        self.reader.set_watermark_ns(self.last_watermark_ns);
        Ok(())
    }
}

impl SearchReader {
    fn reload(&self) -> tantivy::Result<()> {
        self.reader.reload()
    }

    fn set_watermark_ns(&self, ts: i64) {
        self.sync_watermark_ns.store(ts, AtomicOrdering::Release);
    }

    pub fn stats(&self) -> (u64, usize, i64) {
        let searcher = self.reader.searcher();
        (
            searcher.num_docs(),
            searcher.segment_readers().len(),
            self.sync_watermark_ns.load(AtomicOrdering::Acquire),
        )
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
        let cjk_bigrams = extract_cjk_bigrams(q_trimmed);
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

        let searcher = self.reader.searcher();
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
                None,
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
            .upsert_batch(&[direct_title, actor_doc], true, None)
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
            .upsert_batch(&[lib1_kid, lib1_adult, lib1_series, lib2_movie], true, None)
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
                .upsert_batch(&[make_doc(id, "Identical")], true, None)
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
        writer.commit(None).expect("noop commit");
        writer.reset().expect("noop reset");
        writer.upsert_batch(&[], true, None).expect("empty upsert");
        assert!(!writer.has_writer(), "no-op writes must not allocate writer");

        // First mutation allocates writer lazily (uncommitted until release or commit).
        let mut lib2 = make_doc(3, "Alpha Lib2");
        lib2.library_id = 2;
        writer
            .upsert_batch(
                &[make_doc(1, "Alpha One"), make_doc(2, "Alpha Two"), lib2],
                false,
                None,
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

        // Upsert replaces existing doc by item_id and atomically records commit watermark.
        let wm = 1_765_000_000_123_456_789i64;
        writer
            .upsert_batch(&[make_doc(1, "Replacement Title")], true, Some(wm))
            .expect("replace");
        assert_eq!(reader.stats().2, wm);
        assert_eq!(reader.search(&open_search("Replacement")).expect("rep"), vec![1]);
        assert!(!reader.search(&open_search("Alpha")).expect("alpha").contains(&1));

        // Delete item & delete library preserve watermark when None is passed.
        writer.delete_items(&[2], true, None).expect("delete_items");
        assert_eq!(reader.stats().2, wm);
        assert_eq!(reader.search(&open_search("Alpha")).expect("after del"), vec![3]);

        writer.delete_library(2, true, None).expect("delete_library");
        assert!(reader.search(&open_search("Alpha")).expect("after del lib").is_empty());
        assert_eq!(reader.stats().0, 1);
        assert_eq!(reader.stats().2, wm);

        // Reset wipes documents and watermark atomically.
        writer.reset().expect("reset");
        assert_eq!(reader.stats().0, 0);
        assert_eq!(reader.stats().2, 0);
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
    fn format_version_mismatch_wipes_index_and_commit_watermark_persists_across_reopen() {
        let tmp = TestTempDir::new("format-ver");
        let dir = tmp.path();
        let ver_path = dir.join(FORMAT_VERSION_FILE);
        let wm1 = 1_765_000_000_111_222_333i64;
        let wm2 = 1_765_000_100_444_555_666i64;

        // 1. Fresh open writes INDEX_FORMAT_VERSION and atomically commits doc + watermark.
        {
            let (reader, mut writer) = open_engine(Some(dir), 16).expect("fresh open");
            assert_eq!(
                fs::read_to_string(&ver_path).expect("read format.ver").trim(),
                INDEX_FORMAT_VERSION.to_string()
            );
            writer
                .upsert_batch(&[make_doc(1, "Alpha")], true, Some(wm1))
                .expect("upsert");
            assert_eq!(reader.stats().0, 1);
            assert_eq!(reader.stats().2, wm1);
            writer.release_idle_writer().expect("release writer 1");
        }

        // 2. Reopen with matching format.ver preserves existing docs and atomic commit watermark.
        {
            let (reader, mut writer) = open_engine(Some(dir), 16).expect("matching reopen");
            assert_eq!(reader.stats().0, 1);
            assert_eq!(reader.stats().2, wm1);
            // Advancing watermark with no doc changes persists cleanly.
            writer.commit(Some(wm2)).expect("advance watermark");
            assert_eq!(reader.stats().2, wm2);
            writer.release_idle_writer().expect("release writer 1b");
        }
        {
            let (reader, _writer) = open_engine(Some(dir), 16).expect("reopen after wm2");
            assert_eq!(reader.stats().0, 1);
            assert_eq!(reader.stats().2, wm2);
        }

        // 3. Reopen with older format.ver (e.g. v3) wipes stale docs and watermark, then writes current version.
        fs::write(&ver_path, "3\n").expect("write old format.ver");
        {
            let (reader, mut writer) = open_engine(Some(dir), 16).expect("older ver reopen");
            assert_eq!(reader.stats().0, 0, "stale docs must be wiped on version mismatch");
            assert_eq!(reader.stats().2, 0, "watermark must be wiped on version mismatch");
            assert_eq!(
                fs::read_to_string(&ver_path).expect("read rewritten format.ver").trim(),
                INDEX_FORMAT_VERSION.to_string()
            );
            writer
                .upsert_batch(&[make_doc(2, "Beta")], true, Some(wm2))
                .expect("upsert beta");
            assert_eq!(reader.stats().0, 1);
            assert_eq!(reader.stats().2, wm2);
            writer.release_idle_writer().expect("release writer 2");
        }

        // 4. Reopen with missing format.ver also wipes stale docs and watermark.
        fs::remove_file(&ver_path).expect("remove format.ver");
        {
            let (reader, _writer) = open_engine(Some(dir), 16).expect("missing ver reopen");
            assert_eq!(reader.stats().0, 0, "stale docs must be wiped when format.ver is missing");
            assert_eq!(reader.stats().2, 0, "watermark must be wiped when format.ver is missing");
            assert_eq!(
                fs::read_to_string(&ver_path).expect("read recreated format.ver").trim(),
                INDEX_FORMAT_VERSION.to_string()
            );
        }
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

        writer.upsert_batch(&[d1, d2, d3], true, None).expect("upsert");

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
}
