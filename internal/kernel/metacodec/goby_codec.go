package metacodec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// GobyCodec implements strict JSON encoding and decoding for the canonical
// goby.meta.v1 metadata format.
type GobyCodec struct{}

// Name returns the codec identifier "goby".
func (GobyCodec) Name() string { return "goby" }

// Decode parses a bounded, strict goby.meta.v1 JSON document.
func (GobyCodec) Decode(r io.Reader) (CanonicalMetadata, error) {
	raw, err := readBounded(r, maxMetadataBytes)
	if err != nil {
		return CanonicalMetadata{}, err
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	var doc CanonicalMetadata
	if err := dec.Decode(&doc); err != nil {
		return CanonicalMetadata{}, fmt.Errorf("%w: %v", ErrInvalidFormat, err)
	}

	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return CanonicalMetadata{}, fmt.Errorf("%w: unexpected trailing JSON data", ErrInvalidFormat)
	}

	if err := doc.Validate(); err != nil {
		return CanonicalMetadata{}, err
	}
	return doc, nil
}

// Encode serializes doc into canonical indented goby.meta.v1 JSON.
func (GobyCodec) Encode(w io.Writer, doc CanonicalMetadata) error {
	if w == nil {
		return errors.New("metacodec: nil writer")
	}

	out := doc
	if out.Format == "" {
		out.Format = FormatTag
	}
	if out.Version == 0 {
		out.Version = FormatVersion
	}
	if out.Kind == "" {
		out.Kind = KindOther
	}
	if err := out.Validate(); err != nil {
		return err
	}

	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}
