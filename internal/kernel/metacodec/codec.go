package metacodec

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
)

const (
	// maxMetadataBytes bounds single metadata document decoding to 4 MiB.
	maxMetadataBytes = 4 << 20
)

var (
	// ErrPayloadTooLarge indicates the input metadata exceeds maxMetadataBytes.
	ErrPayloadTooLarge = errors.New("metacodec: payload exceeds maximum allowed size")

	// ErrInvalidFormat indicates malformed or unrecognized metadata content.
	ErrInvalidFormat = errors.New("metacodec: invalid metadata format")

	// ErrUnsupportedVersion indicates an unsupported goby.meta schema version.
	ErrUnsupportedVersion = errors.New("metacodec: unsupported metadata format version")

	// ErrEmptyPayload indicates an empty metadata stream.
	ErrEmptyPayload = errors.New("metacodec: empty payload")

	// ErrUnknownCodec indicates a requested codec is not registered.
	ErrUnknownCodec = errors.New("metacodec: unknown codec")
)

// Importer decodes an external or native metadata stream into CanonicalMetadata.
type Importer interface {
	Name() string
	Decode(r io.Reader) (CanonicalMetadata, error)
}

// Exporter encodes CanonicalMetadata into a target metadata format.
type Exporter interface {
	Name() string
	Encode(w io.Writer, doc CanonicalMetadata) error
}

// Codec combines stateless metadata decoding and encoding for one format.
type Codec interface {
	Importer
	Exporter
}

// Registry stores named metadata codecs for lookup by format name.
type Registry struct {
	mu     sync.RWMutex
	codecs map[string]Codec
}

// NewRegistry returns an empty codec Registry.
func NewRegistry() *Registry {
	return &Registry{
		codecs: make(map[string]Codec),
	}
}

// DefaultRegistry returns a Registry pre-populated with Goby's built-in codecs:
// "goby", "emby_nfo", and "plex".
func DefaultRegistry() *Registry {
	r := NewRegistry()
	_ = r.Register(GobyCodec{})
	_ = r.Register(EmbyNFOCodec{})
	_ = r.Register(PlexCodec{})
	return r
}

// Register installs or replaces a codec by its normalized lowercase name.
func (r *Registry) Register(c Codec) error {
	if c == nil {
		return errors.New("metacodec: nil codec")
	}
	name := strings.ToLower(strings.TrimSpace(c.Name()))
	if name == "" {
		return errors.New("metacodec: empty codec name")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.codecs == nil {
		r.codecs = make(map[string]Codec)
	}
	r.codecs[name] = c
	return nil
}

// Get looks up a registered codec by name (case-insensitive).
func (r *Registry) Get(name string) (Codec, bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.codecs[key]
	return c, ok
}

// Names returns all registered codec names in deterministic sorted order.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.codecs))
	for k := range r.codecs {
		names = append(names, k)
	}
	slices.Sort(names)
	return names
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	if r == nil {
		return nil, ErrEmptyPayload
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, fmt.Errorf("metacodec: read payload: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w (%d bytes)", ErrPayloadTooLarge, limit)
	}
	trimmed := bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	if len(bytes.TrimSpace(trimmed)) == 0 {
		return nil, ErrEmptyPayload
	}
	return trimmed, nil
}
