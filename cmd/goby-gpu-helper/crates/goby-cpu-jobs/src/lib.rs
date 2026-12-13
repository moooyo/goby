pub mod bif;
pub mod detect_markers;
pub mod extract_subs;
pub mod imaging;
pub mod probe;

use std::fs::File;
use std::sync::Arc;

use goby_helper_wire::{CancelState, JobResult};
use goby_index::BuildIndexSpec;

/// Executes `build_index` using pure-Rust `goby-index`, wiring `probe::run_probe`
/// when `spec.include_probe` requests fused Phase 2 probe + index construction.
pub fn run_build_index(
    spec: &BuildIndexSpec,
    in_file: Option<File>,
    out_file: File,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    goby_index::run_build_index_with_probe(
        spec,
        in_file,
        out_file,
        cancel,
        Some(
            |s: &BuildIndexSpec, fd: Option<File>, c: &Arc<CancelState>| {
                let probe_spec = probe::ProbeSpec {
                    job_id: s.job_id.clone(),
                    input_url: s.input_url.clone(),
                    input_format: String::new(),
                    scan_reorder_depth: false,
                };
                probe::run_probe(&probe_spec, fd, c)
            },
        ),
    )
}
