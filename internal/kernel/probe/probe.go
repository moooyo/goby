// Package probe defines protocol-neutral media container, stream, and chapter
// fact types shared between the authoritative Rust media engine (`probe.rs`),
// ingest repositories, and background job workers.
package probe

const (
	// SourcePending marks an asset ingested in Phase 1 fast scan whose container
	// streams, HDR metadata, and chapters have not yet been probed by Rust.
	SourcePending = "pending"

	// SourceRust marks an asset probed by the authoritative resident Rust
	// libavformat media engine (`goby-media-worker`).
	SourceRust = "rust"

	// SourceFailed marks an asset that failed deterministic container probing
	// (e.g. corrupt or unreadable media) so on-demand playback does not loop.
	SourceFailed = "failed"

	// Canonical stream kind values for StreamFacts.Kind.
	KindVideo    = "video"
	KindAudio    = "audio"
	KindSubtitle = "subtitle"
)

// AssetFacts holds protocol-neutral technical container facts extracted from a
// media asset by the Rust media engine.
type AssetFacts struct {
	Container       string
	DurationMS      int64
	BitrateBPS      int64
	ProbeSource     string
	AttachmentCount int
	Streams         []StreamFacts
	Chapters        []ChapterFacts
}

// StreamFacts describes one video, audio, or subtitle elementary stream.
type StreamFacts struct {
	Index         int
	Kind          string // "video", "audio", or "subtitle"
	Codec         string
	Profile       string
	CodecLevel    int
	BitDepth      int
	Chroma        string // e.g. "4:2:0", "4:2:2", "4:4:4", "4:0:0"
	Width         int
	Height        int
	BitrateBPS    int64
	FrameRate     float32
	ColorSpace    string
	ColorTransfer string
	DVProfile     int
	DVBLCompatID  int
	DVELPresent   bool
	HDR10Plus     bool
	IsVFR         bool
	Interlaced    bool
	Channels      int
	ChannelLayout string
	SampleRate    int
	Language      string
	Title         string
	IsDefault     bool
	IsForced      bool
}

// ChapterFacts describes one chapter marker in milliseconds.
type ChapterFacts struct {
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
	Title   string `json:"title"`
}
