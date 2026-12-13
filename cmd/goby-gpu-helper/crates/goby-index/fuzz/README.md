# `goby-index` Fuzz Targets (`cargo-fuzz` / libFuzzer)

`goby-index` compiles with `#![forbid(unsafe_code)]` and zero C/`libav*`
dependencies, making it safe to fuzz continuously against untrusted MP4/MKV
inputs without GPU drivers or FFmpeg headers.

## Targets

- `fuzz_index_dispatch`: End-to-end container magic dispatch (`index_multi_audio`)
  plus `goby.idx.v2` binary serialization (`marshal_multi_audio_index`).
- `fuzz_mp4_index`: Direct ISO BMFF / MP4 sample-table, `elst`, and codec box
  parser (`mp4::index_multi_audio_mp4`) plus serialization.
- `fuzz_mkv_index`: Direct EBML / Matroska header, `Cues`, `Cluster`,
  `SimpleBlock`/`BlockGroup` (`ReferenceBlock`), lacing, DoVi `BlockAdditionMapping`,
  and payload-skipping reorder probe (`mkv::index_multi_audio_mkv`) plus serialization.
- `fuzz_codec_helpers`: Binary audio/codec configuration synthesizers (`dOps`,
  `dfLa`, FLAC metadata, AAC `ASC`, `dac3`, `dec3`, ISO-639 normalization, `crc32c`).

## Running Locally or in CI

Requires nightly Rust and `cargo-fuzz`:

```bash
rustup toolchain install nightly
cargo install cargo-fuzz

cd cmd/goby-gpu-helper/crates/goby-index
cargo +nightly fuzz run fuzz_mp4_index -- -max_total_time=60 -max_len=65536
cargo +nightly fuzz run fuzz_mkv_index -- -max_total_time=60 -max_len=65536
cargo +nightly fuzz run fuzz_index_dispatch -- -max_total_time=60 -max_len=65536
cargo +nightly fuzz run fuzz_codec_helpers -- -max_total_time=60 -max_len=4096
```

A deterministic stable-Rust adversarial smoke test (`adversarial_fuzz_smoke_never_panics`)
also runs automatically during `cargo test --workspace --locked`.
