//! Pure-Rust loopback HTTP/1.1 Range client implementing [`PreadSource`] for
//! zero-FFmpeg header-only MKV/MP4 probing of remote S3/WebDAV assets via Go's
//! `LoopbackRangeProxy`.

#![forbid(unsafe_code)]

use std::fmt::Write as _;
use std::io::{self, BufRead, BufReader, Read, Write};
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr, SocketAddr, TcpStream};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use goby_helper_wire::CancelState;

use crate::demux_cache::PreadSource;

const IO_TIMEOUT: Duration = Duration::from_secs(10);
const WINDOW_BYTES: usize = 64 * 1024;
const MAX_HEADER_BYTES: usize = 16 * 1024;

/// Strictly validates an HTTP URL pointing exclusively to IPv4/IPv6 loopback
/// (`http://127.0.0.1:<port>/...` or `http://[::1]:<port>/...`).
fn parse_loopback_http_url(url: &str) -> Option<(SocketAddr, String, String)> {
    let rest = url.strip_prefix("http://")?;
    if rest.is_empty() || rest.bytes().any(|b| b <= 0x20 || b == 0x7f) {
        return None;
    }
    let rest = rest.split('#').next()?;
    let (authority, path) = match rest.find('/') {
        Some(idx) => (&rest[..idx], &rest[idx..]),
        None => (rest, "/"),
    };
    if authority.is_empty() || authority.contains('@') || authority.contains('?') {
        return None;
    }

    if let Some(port_str) = authority.strip_prefix("[::1]:") {
        let port: u16 = port_str.parse().ok()?;
        if port == 0 {
            return None;
        }
        return Some((
            SocketAddr::new(IpAddr::V6(Ipv6Addr::LOCALHOST), port),
            format!("[::1]:{}", port),
            path.to_string(),
        ));
    }

    if let Some(port_str) = authority.strip_prefix("127.0.0.1:") {
        let port: u16 = port_str.parse().ok()?;
        if port == 0 {
            return None;
        }
        return Some((
            SocketAddr::new(IpAddr::V4(Ipv4Addr::LOCALHOST), port),
            format!("127.0.0.1:{}", port),
            path.to_string(),
        ));
    }

    None
}

struct ResponseHead {
    status: u16,
    content_length: Option<u64>,
    accept_ranges_bytes: bool,
    connection_close: bool,
    chunked: bool,
}

fn read_response_head(reader: &mut BufReader<TcpStream>) -> io::Result<ResponseHead> {
    let mut line_buf = Vec::with_capacity(128);
    let mut total_bytes = 0usize;

    let n = reader.read_until(b'\n', &mut line_buf)?;
    if n == 0 {
        return Err(io::Error::new(
            io::ErrorKind::UnexpectedEof,
            "EOF reading HTTP status line",
        ));
    }
    total_bytes += n;
    if total_bytes > MAX_HEADER_BYTES {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            "HTTP response header too large",
        ));
    }

    let status_line = std::str::from_utf8(&line_buf)
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidData, "non-UTF8 HTTP status line"))?
        .trim_end_matches(['\r', '\n']);
    let mut parts = status_line.split_ascii_whitespace();
    let version = parts
        .next()
        .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidData, "missing HTTP version"))?;
    if !version.starts_with("HTTP/1.") {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            "unsupported HTTP version",
        ));
    }
    let is_http10 = version == "HTTP/1.0";
    let status: u16 = parts
        .next()
        .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidData, "missing HTTP status code"))?
        .parse()
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidData, "invalid HTTP status code"))?;

    let mut content_length: Option<u64> = None;
    let mut accept_ranges_bytes = false;
    let mut saw_close = false;
    let mut saw_keep_alive = false;
    let mut chunked = false;

    loop {
        line_buf.clear();
        let n = reader.read_until(b'\n', &mut line_buf)?;
        if n == 0 {
            return Err(io::Error::new(
                io::ErrorKind::UnexpectedEof,
                "EOF reading HTTP headers",
            ));
        }
        total_bytes += n;
        if total_bytes > MAX_HEADER_BYTES {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                "HTTP response headers exceed limit",
            ));
        }

        let line = std::str::from_utf8(&line_buf)
            .map_err(|_| io::Error::new(io::ErrorKind::InvalidData, "non-UTF8 HTTP header"))?
            .trim_end_matches(['\r', '\n']);
        if line.is_empty() {
            break;
        }
        let Some((raw_name, raw_val)) = line.split_once(':') else {
            continue;
        };
        let val = raw_val.trim();
        if raw_name.trim().eq_ignore_ascii_case("content-length") {
            let cl: u64 = val.parse().map_err(|_| {
                io::Error::new(io::ErrorKind::InvalidData, "invalid Content-Length")
            })?;
            content_length = Some(cl);
        } else if raw_name.trim().eq_ignore_ascii_case("accept-ranges") {
            if val
                .split(',')
                .any(|tok| tok.trim().eq_ignore_ascii_case("bytes"))
            {
                accept_ranges_bytes = true;
            }
        } else if raw_name.trim().eq_ignore_ascii_case("connection") {
            for tok in val.split(',') {
                let t = tok.trim();
                if t.eq_ignore_ascii_case("close") {
                    saw_close = true;
                } else if t.eq_ignore_ascii_case("keep-alive") {
                    saw_keep_alive = true;
                }
            }
        } else if raw_name.trim().eq_ignore_ascii_case("transfer-encoding") {
            if val
                .split(',')
                .any(|tok| !tok.trim().is_empty() && !tok.trim().eq_ignore_ascii_case("identity"))
            {
                chunked = true;
            }
        }
    }

    let connection_close = saw_close || (is_http10 && !saw_keep_alive);
    Ok(ResponseHead {
        status,
        content_length,
        accept_ranges_bytes,
        connection_close,
        chunked,
    })
}

fn connect_stream(addr: SocketAddr) -> io::Result<BufReader<TcpStream>> {
    let stream = TcpStream::connect_timeout(&addr, IO_TIMEOUT)?;
    let _ = stream.set_nodelay(true);
    stream.set_read_timeout(Some(IO_TIMEOUT))?;
    stream.set_write_timeout(Some(IO_TIMEOUT))?;
    Ok(BufReader::new(stream))
}

struct HttpRangeInner {
    stream: Option<BufReader<TcpStream>>,
    head_buf: Vec<u8>,
    win_start: u64,
    win_buf: Vec<u8>,
}

/// Persistent HTTP/1.1 `Range` reader restricted to loopback URLs with a 64 KiB
/// read-window cache so small sequential/nearby container header reads coalesce
/// into 1-3 loopback Range GETs.
pub struct LoopbackRangeSource {
    addr: SocketAddr,
    host_header: String,
    path: String,
    file_size: u64,
    cancel: Arc<CancelState>,
    inner: Mutex<HttpRangeInner>,
}

impl LoopbackRangeSource {
    /// Opens a loopback HTTP/1.1 Range source by issuing `HEAD <path>` to verify
    /// HTTP 200, `Accept-Ranges: bytes`, and `Content-Length`. Returns `None` for
    /// any non-loopback URL, unsupported server, or I/O error so callers can fall
    /// back seamlessly to FFmpeg.
    pub fn open(url: &str, cancel: Arc<CancelState>) -> Option<Self> {
        if cancel.is_canceled_or_shutdown() {
            return None;
        }
        let (addr, host_header, path) = parse_loopback_http_url(url)?;
        let mut reader = connect_stream(addr).ok()?;

        let mut req = String::with_capacity(path.len() + host_header.len() + 64);
        let _ = write!(
            req,
            "HEAD {} HTTP/1.1\r\nHost: {}\r\nConnection: keep-alive\r\n\r\n",
            path, host_header
        );
        reader.get_mut().write_all(req.as_bytes()).ok()?;

        let head = read_response_head(&mut reader).ok()?;
        if head.status != 200 || !head.accept_ranges_bytes || head.chunked {
            return None;
        }
        let file_size = head.content_length?;
        let stream = if head.connection_close {
            None
        } else {
            Some(reader)
        };

        Some(Self {
            addr,
            host_header,
            path,
            file_size,
            cancel,
            inner: Mutex::new(HttpRangeInner {
                stream,
                head_buf: Vec::new(),
                win_start: 0,
                win_buf: Vec::new(),
            }),
        })
    }

    #[inline]
    pub fn len(&self) -> u64 {
        self.file_size
    }

    #[inline]
    pub fn is_empty(&self) -> bool {
        self.file_size == 0
    }

    fn fetch_range(
        &self,
        stream_slot: &mut Option<BufReader<TcpStream>>,
        start: u64,
        end: u64,
        dst: &mut [u8],
    ) -> io::Result<usize> {
        let mut req_buf = String::with_capacity(self.path.len() + self.host_header.len() + 96);
        let _ = write!(
            req_buf,
            "GET {} HTTP/1.1\r\nHost: {}\r\nRange: bytes={}-{}\r\nConnection: keep-alive\r\n\r\n",
            self.path, self.host_header, start, end
        );

        let mut retried = false;
        loop {
            if self.cancel.is_canceled_or_shutdown() {
                return Err(io::Error::new(
                    io::ErrorKind::ConnectionAborted,
                    "loopback range read canceled",
                ));
            }
            let reused = stream_slot.is_some();
            if stream_slot.is_none() {
                *stream_slot = Some(connect_stream(self.addr)?);
            }
            let reader = stream_slot.as_mut().expect("stream connected");
            let head_res = reader
                .get_mut()
                .write_all(req_buf.as_bytes())
                .and_then(|()| read_response_head(reader));
            let head = match head_res {
                Ok(h) => h,
                Err(e) => {
                    *stream_slot = None;
                    if reused && !retried {
                        retried = true;
                        continue;
                    }
                    return Err(e);
                }
            };

            if head.chunked || head.status != 206 {
                *stream_slot = None;
                return Err(io::Error::new(
                    io::ErrorKind::InvalidData,
                    format!("unexpected HTTP {} for loopback range GET", head.status),
                ));
            }
            let Some(cl) = head.content_length else {
                *stream_slot = None;
                return Err(io::Error::new(
                    io::ErrorKind::InvalidData,
                    "missing Content-Length on 206 response",
                ));
            };
            if cl == 0 {
                *stream_slot = None;
                return Err(io::Error::new(
                    io::ErrorKind::UnexpectedEof,
                    "empty 206 range response",
                ));
            }
            if cl > dst.len() as u64 {
                *stream_slot = None;
                return Err(io::Error::new(
                    io::ErrorKind::InvalidData,
                    "206 Content-Length exceeds requested range",
                ));
            }
            let n = cl as usize;
            if let Err(e) = reader.read_exact(&mut dst[..n]) {
                *stream_slot = None;
                return Err(e);
            }
            if head.connection_close {
                *stream_slot = None;
            }
            return Ok(n);
        }
    }
}

impl PreadSource for LoopbackRangeSource {
    fn read_at_pos(&self, buf: &mut [u8], offset: u64) -> io::Result<usize> {
        if buf.is_empty() || offset >= self.file_size {
            return Ok(0);
        }
        if self.cancel.is_canceled_or_shutdown() {
            return Err(io::Error::new(
                io::ErrorKind::ConnectionAborted,
                "loopback range read canceled",
            ));
        }

        let want = (buf.len() as u64).min(self.file_size - offset) as usize;
        let mut inner = self.inner.lock().unwrap_or_else(|e| e.into_inner());

        // 1. Serve directly from the pinned [0, 64 KiB) head buffer or the active
        //    64 KiB read-window cache on hit. Keeping head_buf pinned prevents
        //    re-fetching container headers when MKV attachment metadata is parsed
        //    after seeking to Cluster/Cues at EOF.
        if !inner.head_buf.is_empty() && offset.saturating_add(want as u64) <= inner.head_buf.len() as u64 {
            let start = offset as usize;
            buf[..want].copy_from_slice(&inner.head_buf[start..start + want]);
            return Ok(want);
        }
        let win_end = inner.win_start.saturating_add(inner.win_buf.len() as u64);
        if !inner.win_buf.is_empty()
            && offset >= inner.win_start
            && offset.saturating_add(want as u64) <= win_end
        {
            let rel = (offset - inner.win_start) as usize;
            buf[..want].copy_from_slice(&inner.win_buf[rel..rel + want]);
            return Ok(want);
        }

        // Helper closure: find the longest cached prefix at `offset` across the
        // pinned head window and sliding window, returning `(from_head, rel, len)`.
        let cached_prefix = |head: &[u8], win_start: u64, win: &[u8]| -> Option<(bool, usize, usize)> {
            let head_avail = if offset < head.len() as u64 {
                ((head.len() as u64 - offset) as usize).min(want)
            } else {
                0
            };
            let w_end = win_start.saturating_add(win.len() as u64);
            let win_avail = if !win.is_empty() && offset >= win_start && offset < w_end {
                ((w_end - offset) as usize).min(want)
            } else {
                0
            };
            if head_avail == 0 && win_avail == 0 {
                None
            } else if head_avail >= win_avail {
                Some((true, offset as usize, head_avail))
            } else {
                Some((false, (offset - win_start) as usize, win_avail))
            }
        };

        // 2. Small read (<= 64 KiB): fetch a 64 KiB window into RAM so nearby
        //    header reads coalesce into a single HTTP Range GET. If a cached
        //    prefix already covers the start of this read (e.g. crossing the
        //    64 KiB head/window boundary), copy it first and fetch only the tail.
        if want <= WINDOW_BYTES {
            let pin_head = inner.head_buf.is_empty()
                && offset.saturating_add(want as u64) <= WINDOW_BYTES as u64;
            let HttpRangeInner {
                stream,
                head_buf,
                win_start,
                win_buf,
            } = &mut *inner;
            if pin_head {
                let fetch_end = (WINDOW_BYTES as u64).min(self.file_size) - 1;
                let fetch_len = (fetch_end + 1) as usize;
                head_buf.resize(fetch_len, 0);
                match self.fetch_range(stream, 0, fetch_end, head_buf) {
                    Ok(n) => {
                        head_buf.truncate(n);
                        let rel = (offset as usize).min(n);
                        let to_copy = want.min(n.saturating_sub(rel));
                        buf[..to_copy].copy_from_slice(&head_buf[rel..rel + to_copy]);
                        return Ok(to_copy);
                    }
                    Err(e) => {
                        head_buf.clear();
                        return Err(e);
                    }
                }
            }

            let mut prefix_len = 0usize;
            if let Some((from_head, rel, avail)) = cached_prefix(head_buf, *win_start, win_buf) {
                if from_head {
                    buf[..avail].copy_from_slice(&head_buf[rel..rel + avail]);
                } else {
                    buf[..avail].copy_from_slice(&win_buf[rel..rel + avail]);
                }
                prefix_len = avail;
            }
            let fetch_start = offset + prefix_len as u64;
            let fetch_end = fetch_start
                .saturating_add(WINDOW_BYTES as u64)
                .min(self.file_size)
                - 1;
            let fetch_len = (fetch_end - fetch_start + 1) as usize;
            win_buf.resize(fetch_len, 0);
            match self.fetch_range(stream, fetch_start, fetch_end, win_buf) {
                Ok(n) => {
                    win_buf.truncate(n);
                    *win_start = fetch_start;
                    let rem_copy = (want - prefix_len).min(n);
                    buf[prefix_len..prefix_len + rem_copy].copy_from_slice(&win_buf[..rem_copy]);
                    return Ok(prefix_len + rem_copy);
                }
                Err(e) => {
                    win_buf.clear();
                    return Err(e);
                }
            }
        }

        // 3. Large read (> 64 KiB): reuse any cached prefix in `head_buf` or
        //    `win_buf`, then fetch only the uncached suffix directly without
        //    clobbering the small header window.
        let mut total = 0usize;
        if let Some((from_head, rel, avail)) =
            cached_prefix(&inner.head_buf, inner.win_start, &inner.win_buf)
        {
            if from_head {
                buf[..avail].copy_from_slice(&inner.head_buf[rel..rel + avail]);
            } else {
                buf[..avail].copy_from_slice(&inner.win_buf[rel..rel + avail]);
            }
            total = avail;
        }
        while total < want {
            let cur_off = offset + total as u64;
            let end = offset + want as u64 - 1;
            let n = self.fetch_range(&mut inner.stream, cur_off, end, &mut buf[total..want])?;
            if n == 0 {
                break;
            }
            total += n;
        }
        Ok(total)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::demux_cache::{read_exact_at, read_range_at, BufferedPread};
    use std::net::TcpListener;
    use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
    use std::thread;

    struct MockRangeServer {
        url: String,
        head_count: Arc<AtomicUsize>,
        get_count: Arc<AtomicUsize>,
        bytes_served: Arc<AtomicUsize>,
        conn_count: Arc<AtomicUsize>,
        stop: Arc<AtomicBool>,
        handle: Option<thread::JoinHandle<()>>,
    }

    impl MockRangeServer {
        fn start(
            payload: Vec<u8>,
            max_chunk: Option<usize>,
            close_after_first_get: bool,
        ) -> Self {
            let listener = TcpListener::bind("127.0.0.1:0").expect("bind loopback");
            let addr = listener.local_addr().unwrap();
            listener.set_nonblocking(true).unwrap();

            let head_count = Arc::new(AtomicUsize::new(0));
            let get_count = Arc::new(AtomicUsize::new(0));
            let bytes_served = Arc::new(AtomicUsize::new(0));
            let conn_count = Arc::new(AtomicUsize::new(0));
            let stop = Arc::new(AtomicBool::new(false));

            let hc = Arc::clone(&head_count);
            let gc = Arc::clone(&get_count);
            let bs = Arc::clone(&bytes_served);
            let cc = Arc::clone(&conn_count);
            let st = Arc::clone(&stop);

            let handle = thread::spawn(move || {
                while !st.load(Ordering::Relaxed) {
                    match listener.accept() {
                        Ok((stream, _)) => {
                            cc.fetch_add(1, Ordering::SeqCst);
                            let _ = stream.set_nonblocking(false);
                            let _ = stream.set_read_timeout(Some(Duration::from_secs(2)));
                            let _ = stream.set_write_timeout(Some(Duration::from_secs(2)));
                            let mut reader = BufReader::new(stream);
                            loop {
                                let mut req_line = String::new();
                                match reader.read_line(&mut req_line) {
                                    Ok(0) | Err(_) => break,
                                    Ok(_) => {}
                                }
                                let mut range_hdr = String::new();
                                loop {
                                    let mut hline = String::new();
                                    match reader.read_line(&mut hline) {
                                        Ok(0) | Err(_) => break,
                                        Ok(_) => {
                                            let trimmed = hline.trim_end_matches(['\r', '\n']);
                                            if trimmed.is_empty() {
                                                break;
                                            }
                                            if let Some((k, v)) = trimmed.split_once(':') {
                                                if k.trim().eq_ignore_ascii_case("range") {
                                                    range_hdr = v.trim().to_string();
                                                }
                                            }
                                        }
                                    }
                                }

                                let method = req_line.split_ascii_whitespace().next().unwrap_or("");
                                if method == "HEAD" {
                                    hc.fetch_add(1, Ordering::SeqCst);
                                    let resp = format!(
                                        "HTTP/1.1 200 OK\r\nAccept-Ranges: bytes\r\nContent-Length: {}\r\nConnection: keep-alive\r\n\r\n",
                                        payload.len()
                                    );
                                    if reader.get_mut().write_all(resp.as_bytes()).is_err() {
                                        break;
                                    }
                                } else if method == "GET" {
                                    let n_get = gc.fetch_add(1, Ordering::SeqCst) + 1;
                                    let Some(spec) = range_hdr.strip_prefix("bytes=") else {
                                        let _ = reader.get_mut().write_all(
                                            b"HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
                                        );
                                        break;
                                    };
                                    let Some((s_str, e_str)) = spec.split_once('-') else {
                                        break;
                                    };
                                    let start: usize = s_str.parse().unwrap_or(0);
                                    let mut end: usize = e_str
                                        .parse()
                                        .unwrap_or(payload.len().saturating_sub(1))
                                        .min(payload.len().saturating_sub(1));
                                    if let Some(cap) = max_chunk {
                                        if end >= start && (end - start + 1) > cap {
                                            end = start + cap - 1;
                                        }
                                    }
                                    let slice = &payload[start..=end];
                                    bs.fetch_add(slice.len(), Ordering::SeqCst);
                                    let conn_hdr = if close_after_first_get && n_get == 1 {
                                        "close"
                                    } else {
                                        "keep-alive"
                                    };
                                    let resp = format!(
                                        "HTTP/1.1 206 Partial Content\r\nAccept-Ranges: bytes\r\nContent-Range: bytes {}-{}/{}\r\nContent-Length: {}\r\nConnection: {}\r\n\r\n",
                                        start,
                                        end,
                                        payload.len(),
                                        slice.len(),
                                        conn_hdr
                                    );
                                    if reader.get_mut().write_all(resp.as_bytes()).is_err()
                                        || reader.get_mut().write_all(slice).is_err()
                                    {
                                        break;
                                    }
                                    if close_after_first_get && n_get == 1 {
                                        break;
                                    }
                                } else {
                                    break;
                                }
                            }
                        }
                        Err(e) if e.kind() == io::ErrorKind::WouldBlock => {
                            thread::sleep(Duration::from_millis(5));
                        }
                        Err(_) => break,
                    }
                }
            });

            Self {
                url: format!("http://{}/range/testnonce", addr),
                head_count,
                get_count,
                bytes_served,
                conn_count,
                stop,
                handle: Some(handle),
            }
        }
    }

    impl Drop for MockRangeServer {
        fn drop(&mut self) {
            self.stop.store(true, Ordering::Relaxed);
            if let Some(h) = self.handle.take() {
                let _ = h.join();
            }
        }
    }

    #[test]
    fn parse_loopback_http_url_accepts_only_v4_and_v6_loopback() {
        assert!(parse_loopback_http_url("http://127.0.0.1:18080/range/abc").is_some());
        assert!(parse_loopback_http_url("http://[::1]:18080/range/abc").is_some());

        for bad in [
            "",
            "/tmp/local.mkv",
            "https://127.0.0.1:18080/range/abc",
            "http://localhost:18080/range/abc",
            "http://127.0.0.2:18080/range/abc",
            "http://169.254.169.254:80/latest/meta-data/",
            "http://10.0.0.5:9000/bucket/clip.mkv",
            "http://example.com:80/clip.mkv",
            "http://127.0.0.1/no-port",
            "http://127.0.0.1:0/zero-port",
            "http://user:pass@127.0.0.1:18080/range/abc",
            "http://127.0.0.1:18080/range/a\r\nX-Evil: 1",
        ] {
            assert!(
                parse_loopback_http_url(bad).is_none(),
                "expected non-loopback/invalid URL {:?} to be rejected",
                bad
            );
        }
    }

    #[test]
    fn loopback_range_source_coalesces_small_reads_and_reuses_keepalive() {
        let payload: Vec<u8> = (0..300_000u32).map(|i| ((i * 31 + 7) & 0xff) as u8).collect();
        let srv = MockRangeServer::start(payload.clone(), None, false);
        let cancel = Arc::new(CancelState::new());

        let src = LoopbackRangeSource::open(&srv.url, cancel).expect("open loopback range source");
        assert_eq!(src.len(), payload.len() as u64);
        assert_eq!(srv.head_count.load(Ordering::SeqCst), 1);

        // Multiple small reads within the first 64 KiB must coalesce into 1 HTTP Range GET.
        let mut h1 = [0u8; 8];
        let mut h2 = [0u8; 16];
        let mut h3 = [0u8; 32];
        read_exact_at(&src, 0, &mut h1).unwrap();
        read_exact_at(&src, 32, &mut h2).unwrap();
        read_exact_at(&src, 4096, &mut h3).unwrap();
        assert_eq!(&h1, &payload[0..8]);
        assert_eq!(&h2, &payload[32..48]);
        assert_eq!(&h3, &payload[4096..4128]);
        assert_eq!(
            srv.get_count.load(Ordering::SeqCst),
            1,
            "small nearby reads must coalesce into a single 64 KiB window GET"
        );

        // BufferedPread reading from offset 0 should hit the same cached 64 KiB window (still 1 GET!).
        let mut bp = BufferedPread::new(&src, src.len(), 0, 8192);
        assert_eq!(&bp.peek(16).unwrap()[..16], &payload[0..16]);
        assert_eq!(srv.get_count.load(Ordering::SeqCst), 1);

        // Exact large read (> 64 KiB) fetches directly without clobbering the small header window.
        let big = read_range_at(&src, 100_000, 150_000).unwrap();
        assert_eq!(big.as_slice(), &payload[100_000..250_000]);
        assert_eq!(srv.get_count.load(Ordering::SeqCst), 2);

        // Small header window at offset 0 is STILL warm after the large read!
        let mut h4 = [0u8; 8];
        read_exact_at(&src, 128, &mut h4).unwrap();
        assert_eq!(&h4, &payload[128..136]);
        assert_eq!(srv.get_count.load(Ordering::SeqCst), 2);

        // Entire HEAD + 2 GETs reused a single persistent keep-alive TCP connection.
        assert_eq!(srv.conn_count.load(Ordering::SeqCst), 1);
    }

    #[test]
    fn loopback_range_source_handles_partial_large_reads_and_keepalive_reconnect() {
        let payload: Vec<u8> = (0..260_000u32).map(|i| ((i * 13 + 5) & 0xff) as u8).collect();
        // Server caps each 206 response to 60 KiB and closes after the first GET.
        let srv = MockRangeServer::start(payload.clone(), Some(60 * 1024), true);
        let cancel = Arc::new(CancelState::new());

        let src = LoopbackRangeSource::open(&srv.url, cancel).expect("open");
        // First small read triggers GET #1 (server replies Connection: close).
        let mut head = [0u8; 16];
        read_exact_at(&src, 0, &mut head).unwrap();
        assert_eq!(&head, &payload[0..16]);

        // Second large read (> 64 KiB) reconnects cleanly and loops across partial 60 KiB chunks.
        let big = read_range_at(&src, 80_000, 140_000).unwrap();
        assert_eq!(big.as_slice(), &payload[80_000..220_000]);
        assert!(srv.conn_count.load(Ordering::SeqCst) >= 2);
        assert!(srv.get_count.load(Ordering::SeqCst) >= 4);
    }

    #[test]
    fn loopback_range_source_reuses_cached_prefix_on_overlapping_and_large_reads() {
        let payload: Vec<u8> = (0..300_000u32).map(|i| ((i * 19 + 3) & 0xff) as u8).collect();
        let srv = MockRangeServer::start(payload.clone(), None, false);
        let cancel = Arc::new(CancelState::new());

        let src = LoopbackRangeSource::open(&srv.url, cancel).expect("open");

        // 1. Prime head_buf [0..64 KiB) with a 16-byte header peek.
        let mut hdr = [0u8; 16];
        read_exact_at(&src, 32, &mut hdr).unwrap();
        assert_eq!(&hdr, &payload[32..48]);
        assert_eq!(srv.bytes_served.load(Ordering::SeqCst), WINDOW_BYTES);

        // 2. Large (> 64 KiB) read starting at offset 48 (like a 100 KiB moov/Tracks
        //    element immediately following its header) must reuse [48..65536) from
        //    head_buf and only fetch [65536..100048) over HTTP.
        let big = read_range_at(&src, 48, 100_000).unwrap();
        assert_eq!(big.as_slice(), &payload[48..100_048]);
        assert_eq!(
            srv.bytes_served.load(Ordering::SeqCst),
            100_048,
            "large read overlapping head_buf must not re-download the first 64 KiB"
        );

        // 3. Small read crossing the 64 KiB head_buf boundary copies [60 KiB..64 KiB)
        //    from head_buf and fetches the sliding window starting at 64 KiB.
        let cross = read_range_at(&src, (WINDOW_BYTES - 4096) as u64, 8192).unwrap();
        assert_eq!(
            cross.as_slice(),
            &payload[WINDOW_BYTES - 4096..WINDOW_BYTES + 4096]
        );
        assert_eq!(
            srv.bytes_served.load(Ordering::SeqCst),
            100_048 + WINDOW_BYTES,
            "boundary-crossing small read must start sliding window at 64 KiB"
        );

        // 4. Large read overlapping win_buf [64 KiB..128 KiB) must only fetch
        //    [128 KiB..220_000) over HTTP.
        let big2 = read_range_at(&src, WINDOW_BYTES as u64 + 1024, 220_000 - (WINDOW_BYTES + 1024)).unwrap();
        assert_eq!(big2.as_slice(), &payload[WINDOW_BYTES + 1024..220_000]);
        assert_eq!(
            srv.bytes_served.load(Ordering::SeqCst),
            100_048 + WINDOW_BYTES + (220_000 - 2 * WINDOW_BYTES),
            "large read overlapping win_buf must reuse sliding window prefix"
        );
    }
}
