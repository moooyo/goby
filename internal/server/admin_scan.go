package server

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"unicode/utf8"

	"github.com/moooyo/goby/internal/library"
)

const maxAdminScanBodyBytes = 64 * 1024

// decodeScanOptions preserves legacy empty POSTs while making cache-bypass and
// targeted-path modes explicit, bounded administrator requests.
func decodeScanOptions(w http.ResponseWriter, r *http.Request) (library.ScanOptions, bool) {
	invalid := func(message string) (library.ScanOptions, bool) {
		apiError(w, r, http.StatusBadRequest, "invalid_input", message)
		return library.ScanOptions{}, false
	}
	if r.URL.RawQuery != "" {
		return invalid("This operation does not accept query parameters.")
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAdminScanBodyBytes)
	data, err := io.ReadAll(r.Body)
	if err != nil || !utf8.Valid(data) {
		return invalid("Supply a UTF-8 JSON object no larger than 64 KiB.")
	}
	if len(data) == 0 {
		return library.ScanOptions{}, true
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		apiError(w, r, http.StatusUnsupportedMediaType, "unsupported_media_type", "Use application/json for this request.")
		return library.ScanOptions{}, false
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return invalid("Supply a JSON object with only the optional ForceProbe and Paths fields.")
	}
	var options library.ScanOptions
	var seenForceProbe, seenPaths bool
	for decoder.More() {
		name, err := decoder.Token()
		if err != nil {
			return invalid("The object contains an unsupported field.")
		}
		switch name {
		case "ForceProbe":
			if seenForceProbe {
				return invalid("Supply ForceProbe at most once.")
			}
			seenForceProbe = true
			var value json.RawMessage
			if err := decoder.Decode(&value); err != nil {
				return invalid("ForceProbe must be a JSON boolean.")
			}
			switch string(bytes.TrimSpace(value)) {
			case "true":
				options.ForceProbe = true
			case "false":
			default:
				return invalid("ForceProbe must be a JSON boolean.")
			}
		case "Paths":
			if seenPaths {
				return invalid("Supply Paths at most once.")
			}
			seenPaths = true
			delim, err := decoder.Token()
			if err != nil || delim != json.Delim('[') {
				return invalid("Paths must be a JSON array of strings.")
			}
			paths := make([]string, 0)
			for decoder.More() {
				if len(paths) >= library.MaxScanTargetPaths {
					return invalid("Paths may contain at most 32 entries.")
				}
				var raw json.RawMessage
				if err := decoder.Decode(&raw); err != nil {
					return invalid("Paths entries must be JSON strings.")
				}
				trimmed := bytes.TrimSpace(raw)
				if len(trimmed) == 0 || trimmed[0] != '"' {
					return invalid("Paths entries must be non-empty JSON strings.")
				}
				var value string
				if err := json.Unmarshal(trimmed, &value); err != nil || value == "" {
					return invalid("Paths entries must be non-empty JSON strings.")
				}
				paths = append(paths, value)
			}
			endDelim, err := decoder.Token()
			if err != nil || endDelim != json.Delim(']') {
				return invalid("Paths must be a valid JSON array.")
			}
			if len(paths) > 0 {
				options.Paths = paths
			}
		default:
			return invalid("The object contains an unsupported field.")
		}
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') {
		return invalid("Supply a valid JSON object.")
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		return invalid("Supply exactly one JSON object.")
	}
	return options, true
}
