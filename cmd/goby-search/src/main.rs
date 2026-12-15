mod engine;
mod tokenizer;
mod wire;

use std::env;
use std::io::{self, Write};
use std::os::unix::io::FromRawFd;
use std::os::unix::net::UnixStream;
use std::path::PathBuf;
use std::process;
use std::sync::Arc;
use std::thread;
use std::time::Duration;

use crossbeam_channel as channel;

use engine::{open_engine, SearchReader, SearchWriter};
use wire::{decode_request, read_frame, write_frame_buf, Request, Response, SCHEMA_VERSION};

struct CliArgs {
    index_dir: Option<PathBuf>,
    writer_heap_mb: usize,
    writer_idle_secs: u64,
    read_threads: usize,
}

fn parse_args() -> CliArgs {
    let mut args = env::args().skip(1);
    let mut index_dir: Option<PathBuf> = None;
    let mut writer_heap_mb: usize = 16;
    let mut writer_idle_secs: u64 = 60;
    let mut read_threads: usize = thread::available_parallelism()
        .map(|n| n.get().clamp(2, 8))
        .unwrap_or(4);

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
            "--writer-idle-secs" => {
                if let Some(val) = args.next() {
                    if let Ok(n) = val.parse::<u64>() {
                        writer_idle_secs = n;
                    }
                }
            }
            "--read-threads" => {
                if let Some(val) = args.next() {
                    if let Ok(n) = val.parse::<usize>() {
                        read_threads = n.clamp(1, 32);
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
        writer_idle_secs,
        read_threads,
    }
}

fn handle_read(reader: &SearchReader, req: Request) -> Response {
    let seq = req.seq();
    match req {
        Request::Hello { .. } | Request::Stats { .. } => {
            let (docs, segs, watermark_ns) = reader.stats();
            let mut r = Response::ok(seq);
            r.schema_version = Some(SCHEMA_VERSION);
            r.doc_count = Some(docs);
            r.segment_count = Some(segs);
            r.sync_watermark_ns = if watermark_ns > 0 {
                Some(watermark_ns)
            } else {
                None
            };
            r
        }
        Request::Ping { .. } => Response::ok(seq),
        Request::Search { query, .. } => match reader.search(&query) {
            Ok(ids) => {
                let mut r = Response::ok(seq);
                r.item_ids = Some(ids);
                r
            }
            Err(e) => Response::err(seq, format!("search: {e}")),
        },
        _ => Response::err(seq, "unexpected op on read lane"),
    }
}

fn handle_write(writer: &mut SearchWriter, req: Request) -> Response {
    let seq = req.seq();
    match req {
        Request::Reset { .. } => match writer.reset() {
            Ok(()) => Response::ok(seq),
            Err(e) => Response::err(seq, format!("reset: {e}")),
        },
        Request::UpsertBatch {
            docs,
            commit,
            watermark_ns,
            ..
        } => match writer.upsert_batch(&docs, commit, watermark_ns) {
            Ok(()) => Response::ok(seq),
            Err(e) => Response::err(seq, format!("upsert_batch: {e}")),
        },
        Request::DeleteItems {
            item_ids,
            commit,
            watermark_ns,
            ..
        } => match writer.delete_items(&item_ids, commit, watermark_ns) {
            Ok(()) => Response::ok(seq),
            Err(e) => Response::err(seq, format!("delete_items: {e}")),
        },
        Request::DeleteLibrary {
            library_id,
            commit,
            watermark_ns,
            ..
        } => match writer.delete_library(library_id, commit, watermark_ns) {
            Ok(()) => Response::ok(seq),
            Err(e) => Response::err(seq, format!("delete_library: {e}")),
        },
        Request::Commit { watermark_ns, .. } => match writer.commit(watermark_ns) {
            Ok(()) => Response::ok(seq),
            Err(e) => Response::err(seq, format!("commit: {e}")),
        },
        _ => Response::err(seq, "unexpected op on write lane"),
    }
}

fn main() {
    let cli = parse_args();
    let (search_reader, mut search_writer) =
        match open_engine(cli.index_dir.as_deref(), cli.writer_heap_mb) {
            Ok(pair) => pair,
            Err(err) => {
                eprintln!("goby-search: failed to open tantivy index: {err}");
                process::exit(2);
            }
        };

    // Inherited anonymous AF_UNIX socketpair passed by Go via cmd.ExtraFiles on fd 3.
    let stream = unsafe { UnixStream::from_raw_fd(3) };
    let mut rx_reader = match stream.try_clone() {
        Ok(r) => io::BufReader::with_capacity(64 * 1024, r),
        Err(err) => {
            eprintln!("goby-search: failed to clone fd 3 socket: {err}");
            process::exit(2);
        }
    };

    // Dedicated response writer thread: workers push responses into a lock-free
    // channel and never serialize on socket writes. Drains any queued burst
    // frames into a single BufWriter flush to minimize syscalls under load.
    let (resp_tx, resp_rx) = channel::unbounded::<Response>();
    let resp_handle = thread::spawn(move || {
        let mut bw = io::BufWriter::with_capacity(64 * 1024, stream);
        let mut scratch = Vec::with_capacity(256);
        while let Ok(first) = resp_rx.recv() {
            if write_frame_buf(&mut bw, &first, &mut scratch).is_err() {
                break;
            }
            while let Ok(more) = resp_rx.try_recv() {
                if write_frame_buf(&mut bw, &more, &mut scratch).is_err() {
                    return;
                }
            }
            if bw.flush().is_err() {
                break;
            }
        }
    });

    // Dedicated single writer thread (never blocks concurrent readers).
    // Drops the Tantivy IndexWriter after writer_idle_secs of write inactivity
    // so idle / read-only nodes return the writer arena immediately to the OS.
    let (write_tx, write_rx) = channel::unbounded::<Request>();
    let write_resp_tx = resp_tx.clone();
    let writer_idle_timeout = Duration::from_secs(cli.writer_idle_secs);
    let write_handle = thread::spawn(move || loop {
        let next = if writer_idle_timeout.is_zero() || !search_writer.has_writer() {
            write_rx.recv().map(Some).map_err(|_| ())
        } else {
            match write_rx.recv_timeout(writer_idle_timeout) {
                Ok(req) => Ok(Some(req)),
                Err(channel::RecvTimeoutError::Timeout) => Ok(None),
                Err(channel::RecvTimeoutError::Disconnected) => Err(()),
            }
        };
        match next {
            Ok(Some(req)) => {
                let resp = handle_write(&mut search_writer, req);
                let _ = write_resp_tx.send(resp);
            }
            Ok(None) => {
                if let Err(err) = search_writer.release_idle_writer() {
                    eprintln!("goby-search: idle writer release error: {err}");
                }
            }
            Err(()) => {
                let _ = search_writer.release_idle_writer();
                break;
            }
        }
    });

    // Lock-free MPMC concurrent read worker pool sharing Arc<SearchReader>.
    let (read_tx, read_rx) = channel::unbounded::<Request>();
    let mut read_handles = Vec::with_capacity(cli.read_threads);
    for _ in 0..cli.read_threads {
        let rx = read_rx.clone();
        let rdr = Arc::clone(&search_reader);
        let out = resp_tx.clone();
        read_handles.push(thread::spawn(move || {
            while let Ok(req) = rx.recv() {
                let resp = handle_read(&rdr, req);
                let _ = out.send(resp);
            }
        }));
    }
    drop(read_rx);

    // Main demux loop: dispatches reads concurrently and writes sequentially.
    let mut shutdown_seq: Option<u64> = None;
    loop {
        let frame = match read_frame(&mut rx_reader) {
            Ok(Some(f)) => f,
            Ok(None) => break,
            Err(err) => {
                eprintln!("goby-search: ipc read error: {err}");
                break;
            }
        };

        let req = match decode_request(&frame) {
            Ok(r) => r,
            Err(err) => {
                let _ = resp_tx.send(Response::err(0, format!("decode request: {err}")));
                continue;
            }
        };

        if let Request::Shutdown { seq } = req {
            shutdown_seq = Some(seq);
            break;
        }

        if req.is_write() {
            if write_tx.send(req).is_err() {
                break;
            }
        } else if read_tx.send(req).is_err() {
            break;
        }
    }

    drop(write_tx);
    drop(read_tx);
    let _ = write_handle.join();
    for h in read_handles {
        let _ = h.join();
    }
    if let Some(seq) = shutdown_seq {
        let _ = resp_tx.send(Response::ok(seq));
    }
    drop(resp_tx);
    let _ = resp_handle.join();
}
