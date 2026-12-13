use std::fs::File;
use std::process::ExitCode;
use std::sync::Arc;

use goby_font_subset::{parse_subset_font_spec, run_subset_font};
use goby_helper_wire::{
    ignore_sigpipe, run_helper_main, CancelState, HelperHandler, JobResult, ReadyInfo,
};

struct FontHelperHandler;

impl HelperHandler for FontHelperHandler {
    fn execute(
        &mut self,
        kind: &str,
        spec: serde_json::Value,
        in_file: Option<File>,
        out_file: Option<File>,
        cancel: &Arc<CancelState>,
    ) -> (String, JobResult, Option<serde_json::Value>) {
        match kind {
            "subset_font" => {
                let spec = match parse_subset_font_spec(spec) {
                    Ok(s) => s,
                    Err(e) => {
                        return (
                            String::new(),
                            JobResult::error(
                                "invalid_request",
                                true,
                                format!("malformed subset_font spec JSON: {}", e),
                            ),
                            None,
                        );
                    }
                };
                let Some(out_file) = out_file else {
                    return (
                        spec.job_id,
                        JobResult::error(
                            "invalid_request",
                            true,
                            "subset_font job requires an attached 'out' fd",
                        ),
                        None,
                    );
                };
                let jid = spec.job_id.clone();
                let (r, val) = run_subset_font(&spec, in_file, out_file, cancel);
                (jid, r, val)
            }
            other => (
                String::new(),
                JobResult::error(
                    "unsupported",
                    true,
                    format!("unsupported job kind '{}'", other),
                ),
                None,
            ),
        }
    }
}

fn main() -> ExitCode {
    ignore_sigpipe();

    run_helper_main("goby-font-helper", |_hello| {
        let ready = ReadyInfo {
            hw_backend: "software".to_string(),
            hw_device: String::new(),
            hw_context_warm: false,
            libav_version: "none (font-only)".to_string(),
            supported_jobs: vec!["subset_font".to_string()],
            max_concurrent_jobs: 1,
        };
        (FontHelperHandler, ready)
    })
}
