//! Reuse ranking across nearby pages without retaining a Tantivy Searcher.
//! Only addresses from the caller's own reader generation may be dereferenced.
use std::collections::VecDeque;
use std::sync::{Arc, Mutex, OnceLock};

use super::{load_stored_summary, Field, GridRanks, GridRequest, GridResult, Searcher, StoredSummary};

const WINDOW: usize = 192;
const MAX_WINDOWS: usize = 32;
const MAX_KEY_BYTES: usize = 4096;
const MAX_SUMMARY_BYTES: usize = 1024;

type Page = (Vec<i64>, Vec<StoredSummary>, usize);
type Flight = Arc<Mutex<Option<Arc<Window>>>>;

#[derive(Default)]
pub(super) struct GridWindows(Mutex<Directory>);

#[derive(Default)]
struct Directory {
    generation: u64,
    entries: VecDeque<(Vec<u8>, Flight)>,
    deep_key: Vec<u8>,
    deep: Option<Plan>,
}

struct Window {
    ranks: GridResult,
    rows: Vec<OnceLock<Box<StoredSummary>>>,
}

// Keep at most one full order per reader, promoted only after two distinct
// deep windows for the same filters. Cap both matching rows and column handles.
const MAX_RANKS: u64 = 1 << 20;
const MAX_SEGMENTS: usize = 64;

#[derive(Clone, Default)]
pub(super) struct Plan(Arc<Mutex<Option<Arc<GridRanks>>>>);

impl Plan {
    pub(super) fn get_or_build(
        &self,
        build: impl FnOnce() -> tantivy::Result<GridRanks>,
    ) -> tantivy::Result<Arc<GridRanks>> {
        let mut guard = self.0.lock().unwrap();
        if let Some(ranks) = &*guard {
            return Ok(Arc::clone(ranks));
        }
        let ranks = Arc::new(build()?);
        *guard = Some(Arc::clone(&ranks));
        Ok(ranks)
    }
}

impl GridWindows {
    pub(super) fn retire_before(&self, generation: u64) {
        let mut dir = self.0.lock().unwrap();
        if generation > dir.generation {
            *dir = Directory {
                generation,
                ..Directory::default()
            };
        }
    }

    fn deep_plan(&self, searcher: &Searcher, query: &mut GridRequest) -> Option<Plan> {
        if query.offset <= super::DEEP_COLLECT_FLAT_THRESHOLD
            || query.offset as u64 >= searcher.num_docs()
            || searcher.num_docs() > MAX_RANKS
            || searcher.segment_readers().len() > MAX_SEGMENTS
        {
            return None;
        }
        let offset = std::mem::take(&mut query.offset);
        let key = serde_json::to_vec(&query).expect("serializable grid query");
        query.offset = offset;
        let mut dir = self.0.lock().unwrap();
        if dir.generation != searcher.generation().generation_id() {
            return None;
        }
        if dir.deep_key != key {
            dir.deep_key = key;
            dir.deep = None;
            return None;
        }
        Some(dir.deep.get_or_insert_with(Plan::default).clone())
    }

    fn reserve(&self, generation: u64, key: Vec<u8>) -> Flight {
        let mut dir = self.0.lock().unwrap();
        if generation < dir.generation {
            // A delayed reader cannot replace a newer directory.
            return Flight::default();
        }
        if generation > dir.generation {
            *dir = Directory {
                generation,
                ..Directory::default()
            };
        }
        if let Some(i) = dir.entries.iter().position(|(k, _)| *k == key) {
            let entry = dir.entries.remove(i).unwrap();
            let flight = Arc::clone(&entry.1);
            dir.entries.push_front(entry);
            return flight;
        }
        if dir.entries.len() == MAX_WINDOWS {
            dir.entries.pop_back();
        }
        let flight = Flight::default();
        dir.entries.push_front((key, Arc::clone(&flight)));
        flight
    }

    pub(super) fn page(
        &self,
        searcher: &Searcher,
        field: Field,
        req: &GridRequest,
        rank: impl FnOnce(&GridRequest, Option<Plan>) -> tantivy::Result<GridResult>,
    ) -> tantivy::Result<Page> {
        // Align to whole pages for page sizes such as 40, 50 and 100 too.
        let page_size = req.limit.clamp(1, WINDOW);
        let span = WINDOW / page_size * page_size;
        let skip = req.offset % span;
        if req.include_ids.is_some()
            || !req.exclude_ids.is_empty()
            || req.limit == 0
            || req.limit > span - skip
            || !bounded_key(req)
        {
            let ranks = rank(req, None)?;
            return materialize(searcher, field, &ranks, None, 0, req.limit);
        }

        // Normalize pagination only. Every access rule, facet and sort option
        // participates in identity, including future fields on GridRequest.
        let mut query = req.clone();
        query.offset -= skip;
        query.limit = span;
        let key = serde_json::to_vec(&query).expect("serializable grid query");
        let flight = self.reserve(searcher.generation().generation_id(), key);
        let window = {
            // The directory lock is not held during a search. Different
            // windows rank concurrently; a failed build remains retryable.
            let mut guard = flight.lock().unwrap();
            if let Some(window) = &*guard {
                Arc::clone(window)
            } else {
                let plan = self.deep_plan(searcher, &mut query);
                let ranks = rank(&query, plan)?;
                let rows = (0..ranks.hits.len()).map(|_| OnceLock::new()).collect();
                let window = Arc::new(Window { ranks, rows });
                *guard = Some(Arc::clone(&window));
                window
            }
        };
        materialize(
            searcher,
            field,
            &window.ranks,
            Some(&window.rows),
            skip,
            req.limit,
        )
    }
}

// Check the encoded size before cloning arbitrary filter vectors.
fn bounded_key(req: &GridRequest) -> bool {
    let mut buf = [0u8; MAX_KEY_BYTES];
    serde_json::to_writer(&mut buf[..], req).is_ok()
}

fn materialize(
    searcher: &Searcher,
    field: Field,
    ranks: &GridResult,
    rows: Option<&[OnceLock<Box<StoredSummary>>]>,
    skip: usize,
    limit: usize,
) -> tantivy::Result<Page> {
    let len = ranks.hits.len().saturating_sub(skip).min(limit);
    let mut ids = Vec::with_capacity(len);
    let mut summaries = Vec::with_capacity(len);
    for i in skip..skip + len {
        let (id, addr) = ranks.hits[i];
        ids.push(id);
        let cell = rows.map(|r| &r[i]);
        if let Some(row) = cell.and_then(OnceLock::get) {
            summaries.push((**row).clone());
        } else {
            let (row, bytes) = load_stored_summary(searcher, field, addr)
                .filter(|(row, _)| row.id == id)
                .ok_or_else(|| {
                    tantivy::TantivyError::SystemError("missing or mismatched grid summary".into())
                })?;
            if let Some(cell) = cell {
                // Never retain unbounded titles or tag vectors. Oversized
                // summaries still use the ranks, but load from the store.
                if row.tags.len() <= 16 && bytes <= MAX_SUMMARY_BYTES {
                    let _ = cell.set(Box::new(row.clone()));
                }
            }
            summaries.push(row);
        }
    }
    Ok((ids, summaries, ranks.total))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::engine::open_engine;
    use std::sync::atomic::{AtomicUsize, Ordering};

    #[test]
    fn adjacent_requests_share_one_build_and_failed_builds_retry() {
        let (reader, _writer) = open_engine(None, 16).unwrap();
        let windows = &reader.windows;
        let field = reader.fields.summary_json;
        let searcher = reader.reader.searcher();
        let query: GridRequest = serde_json::from_str(r#"{"limit":50}"#).unwrap();
        let failed = windows.page(&searcher, field, &query, |_, _| {
            Err(tantivy::TantivyError::SystemError("injected".into()))
        });
        assert!(failed.is_err());
        let calls = AtomicUsize::new(0);
        std::thread::scope(|scope| {
            for i in 0..12 {
                let mut q = query.clone();
                q.offset = i % 3 * 50;
                let calls = &calls;
                let searcher = &searcher;
                scope.spawn(move || {
                    windows.page(searcher, field, &q, |window, _| {
                        calls.fetch_add(1, Ordering::Relaxed);
                        assert_eq!((window.offset, window.limit), (0, 150));
                        Ok(GridResult::default())
                    }).unwrap();
                });
            }
        });
        assert_eq!(calls.load(Ordering::Relaxed), 1);
    }

    #[test]
    fn directory_rejects_late_readers_and_evicts_the_oldest_window() {
        let windows = GridWindows::default();
        let old = windows.reserve(1, vec![0]);
        for i in 1..=MAX_WINDOWS {
            windows.reserve(1, vec![i as u8]);
        }
        assert_eq!(windows.0.lock().unwrap().entries.len(), MAX_WINDOWS);
        assert!(!Arc::ptr_eq(&old, &windows.reserve(1, vec![0])));
        let current = windows.reserve(2, vec![0]);
        let stale = windows.reserve(1, vec![0]);
        assert!(!Arc::ptr_eq(&current, &stale));
        assert!(Arc::ptr_eq(&current, &windows.reserve(2, vec![0])));
        windows.retire_before(3);
        assert!(windows.0.lock().unwrap().entries.is_empty());
    }

    #[test]
    fn personal_sets_large_keys_and_straddling_pages_bypass_the_directory() {
        let (reader, _writer) = open_engine(None, 16).unwrap();
        for raw in [
            r#"{"include_ids":[1]}"#,
            r#"{"exclude_ids":[2]}"#,
            r#"{"limit":193}"#,
            r#"{"offset":189,"limit":24}"#,
        ] {
            let req = serde_json::from_str(raw).unwrap();
            reader.query_grid(&req).unwrap();
        }
        let mut req: GridRequest = serde_json::from_str("{}").unwrap();
        req.tags.push("x".repeat(MAX_KEY_BYTES));
        reader.query_grid(&req).unwrap();
        assert!(reader.windows.0.lock().unwrap().entries.is_empty());
    }
}
