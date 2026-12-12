mod engine;
mod tokenizer;
mod wire;

use std::env;
use std::io;
use std::os::unix::io::FromRawFd;
use std::os::unix::net::UnixStream;
use std::path::PathBuf;
use std::process;

use engine::SearchEngine;
use wire::{read_frame, write_frame, Request, Response, SCHEMA_VERSION};

struct CliArgs {
    index_dir: Option<PathBuf>,
    writer_heap_mb: usize,
}

fn parse_args() -> CliArgs {
    let mut args = env::args().skip(1);
    let mut index_dir: Option<PathBuf> = None;
    let mut writer_heap_mb: usize = 32;

    while let Some(arg) = args.next() {
        match arg.as_str() {
            "--index-dir" => {
                if let Some(val) = args.next() {
                    if !val.trim().is_empty() && val != ":memory:" {
                        index_dir = Some(PathBuf::from(val));
                    }
                }
            }
            "--writer-heap-mb" => {
                if let Some(val) = args.next() {
                    if let Ok(n) = val.parse::<usize>() {
                        writer_heap_mb = n;
                    }
                }
            }
            "--version" => {
                println!("goby-search schema={SCHEMA_VERSION}");
                process::exit(0);
            }
            _ => {}
        }
    }

    CliArgs {
        index_dir,
        writer_heap_mb,
    }
}

fn main() {
    let cli = parse_args();
    let mut engine = match SearchEngine::open(cli.index_dir.as_deref(), cli.writer_heap_mb) {
        Ok(e) => e,
        Err(err) => {
            eprintln!("goby-search: failed to open tantivy index: {err}");
            process::exit(2);
        }
    };

    // Inherited anonymous AF_UNIX socketpair passed by Go via cmd.ExtraFiles on fd 3.
    let mut stream = unsafe { UnixStream::from_raw_fd(3) };
    let mut reader = match stream.try_clone() {
        Ok(r) => io::BufReader::new(r),
        Err(err) => {
            eprintln!("goby-search: failed to clone fd 3 socket: {err}");
            process::exit(2);
        }
    };

    loop {
        let frame = match read_frame(&mut reader) {
            Ok(Some(f)) => f,
            Ok(None) => break, // clean EOF from parent
            Err(err) => {
                eprintln!("goby-search: ipc read error: {err}");
                break;
            }
        };

        let req: Request = match serde_json::from_slice(&frame) {
            Ok(r) => r,
            Err(err) => {
                let resp = Response::err(0, format!("decode request: {err}"));
                let _ = write_frame(&mut stream, &resp);
                continue;
            }
        };

        let seq = req.seq();
        let mut should_exit = false;

        let resp = match req {
            Request::Hello { .. } | Request::Stats { .. } => {
                let (docs, segs) = engine.stats();
                let mut r = Response::ok(seq);
                r.schema_version = Some(SCHEMA_VERSION);
                r.doc_count = Some(docs);
                r.segment_count = Some(segs);
                r
            }
            Request::Ping { .. } => Response::ok(seq),
            Request::Reset { .. } => match engine.reset() {
                Ok(()) => Response::ok(seq),
                Err(e) => Response::err(seq, format!("reset: {e}")),
            },
            Request::UpsertBatch { docs, commit, .. } => match engine.upsert_batch(&docs, commit) {
                Ok(()) => Response::ok(seq),
                Err(e) => Response::err(seq, format!("upsert_batch: {e}")),
            },
            Request::DeleteItems {
                item_ids, commit, ..
            } => match engine.delete_items(&item_ids, commit) {
                Ok(()) => Response::ok(seq),
                Err(e) => Response::err(seq, format!("delete_items: {e}")),
            },
            Request::DeleteLibrary {
                library_id, commit, ..
            } => match engine.delete_library(library_id, commit) {
                Ok(()) => Response::ok(seq),
                Err(e) => Response::err(seq, format!("delete_library: {e}")),
            },
            Request::Commit { .. } => match engine.commit() {
                Ok(()) => Response::ok(seq),
                Err(e) => Response::err(seq, format!("commit: {e}")),
            },
            Request::Search { query, .. } => match engine.search(&query) {
                Ok(ids) => {
                    let mut r = Response::ok(seq);
                    r.item_ids = Some(ids);
                    r
                }
                Err(e) => Response::err(seq, format!("search: {e}")),
            },
            Request::QueryGrid { query, .. } => match engine.query_grid(&query) {
                Ok((ids, total)) => {
                    let mut r = Response::ok(seq);
                    r.item_ids = Some(ids);
                    r.total = Some(total);
                    r
                }
                Err(e) => Response::err(seq, format!("query_grid: {e}")),
            },
            Request::Shutdown { .. } => {
                should_exit = true;
                Response::ok(seq)
            }
        };

        if let Err(err) = write_frame(&mut stream, &resp) {
            eprintln!("goby-search: ipc write error: {err}");
            break;
        }
        if should_exit {
            break;
        }
    }
}
