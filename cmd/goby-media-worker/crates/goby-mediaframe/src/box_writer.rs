//! Safe ISO-BMFF (ISO/IEC 14496-12) box serialization helpers.

/// Standard 3x3 fixed-point unity transformation matrix (36 bytes) for `mvhd`/`tkhd`.
pub(crate) const IDENTITY_MATRIX: [u8; 36] = [
    0x00, 0x01, 0x00, 0x00, // a = 1.0
    0x00, 0x00, 0x00, 0x00, // b = 0
    0x00, 0x00, 0x00, 0x00, // u = 0
    0x00, 0x00, 0x00, 0x00, // c = 0
    0x00, 0x01, 0x00, 0x00, // d = 1.0
    0x00, 0x00, 0x00, 0x00, // v = 0
    0x00, 0x00, 0x00, 0x00, // x = 0
    0x00, 0x00, 0x00, 0x00, // y = 0
    0x40, 0x00, 0x00, 0x00, // w = 1.0 (2.30 fixed point)
];

/// Encodes an ISO 639-2/T three-letter language code into the packed 15-bit
/// `mdhd.language` field. Defaults to `"und"` (`0x55C4`) for empty/invalid input.
pub(crate) fn encode_iso639_lang(lang: &str) -> u16 {
    let bytes = lang.as_bytes();
    if bytes.len() == 3 && bytes.iter().all(|b| b.is_ascii_alphabetic()) {
        let c0 = (bytes[0].to_ascii_lowercase() - 0x60) as u16;
        let c1 = (bytes[1].to_ascii_lowercase() - 0x60) as u16;
        let c2 = (bytes[2].to_ascii_lowercase() - 0x60) as u16;
        return (c0 << 10) | (c1 << 5) | c2;
    }
    // "und": ('u'-0x60)=21, ('n'-0x60)=14, ('d'-0x60)=4 => 0x55C4
    0x55C4
}

/// Zero-unsafe big-endian ISO-BMFF box writer operating directly on a reusable `Vec<u8>`.
pub(crate) struct BoxWriter<'a> {
    buf: &'a mut Vec<u8>,
}

impl<'a> BoxWriter<'a> {
    pub(crate) fn new(buf: &'a mut Vec<u8>) -> Self {
        Self { buf }
    }

    pub(crate) fn len(&self) -> usize {
        self.buf.len()
    }

    pub(crate) fn begin_box(&mut self, fourcc: &[u8; 4]) -> usize {
        let start = self.buf.len();
        self.buf.extend_from_slice(&[0u8; 4]);
        self.buf.extend_from_slice(fourcc);
        start
    }

    pub(crate) fn begin_full_box(&mut self, fourcc: &[u8; 4], version: u8, flags: u32) -> usize {
        let start = self.begin_box(fourcc);
        self.buf.push(version);
        self.buf.push(((flags >> 16) & 0xFF) as u8);
        self.buf.push(((flags >> 8) & 0xFF) as u8);
        self.buf.push((flags & 0xFF) as u8);
        start
    }

    pub(crate) fn end_box(&mut self, start: usize) {
        let size = (self.buf.len() - start) as u32;
        self.buf[start..start + 4].copy_from_slice(&size.to_be_bytes());
    }

    pub(crate) fn patch_i32_at(&mut self, pos: usize, val: i32) {
        self.buf[pos..pos + 4].copy_from_slice(&val.to_be_bytes());
    }

    pub(crate) fn u8(&mut self, v: u8) {
        self.buf.push(v);
    }

    pub(crate) fn u16(&mut self, v: u16) {
        self.buf.extend_from_slice(&v.to_be_bytes());
    }

    pub(crate) fn i16(&mut self, v: i16) {
        self.buf.extend_from_slice(&v.to_be_bytes());
    }

    pub(crate) fn u32(&mut self, v: u32) {
        self.buf.extend_from_slice(&v.to_be_bytes());
    }

    pub(crate) fn i32(&mut self, v: i32) {
        self.buf.extend_from_slice(&v.to_be_bytes());
    }

    pub(crate) fn u64(&mut self, v: u64) {
        self.buf.extend_from_slice(&v.to_be_bytes());
    }

    pub(crate) fn i64(&mut self, v: i64) {
        self.buf.extend_from_slice(&v.to_be_bytes());
    }

    pub(crate) fn fourcc(&mut self, fourcc: &[u8; 4]) {
        self.buf.extend_from_slice(fourcc);
    }

    pub(crate) fn zeros(&mut self, count: usize) {
        self.buf.resize(self.buf.len() + count, 0);
    }

    pub(crate) fn raw(&mut self, bytes: &[u8]) {
        self.buf.extend_from_slice(bytes);
    }
}
