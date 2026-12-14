//go:build ignore

// Verify only the disposable local fixtures from media-plane-fixtures.py.
// Feed pipe-separated rows from media-plane-verify.sql on stdin.
package main

import (
	"bufio"
	"bytes"
	"fmt"
	"image/jpeg"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/kernel/bif"
	"github.com/moooyo/goby/internal/kernel/cmaf"
)

func blob(root, key string) []byte {
	if len(key) != 64 || strings.Trim(key, "0123456789abcdef") != "" {
		log.Fatal("missing or malformed fixture blob key")
	}
	data, err := os.ReadFile(filepath.Join(root, key[:2], key[2:4], key))
	if err != nil || len(data) == 0 {
		log.Fatal("unreadable fixture blob")
	}
	return data
}

func main() {
	if len(os.Args) != 4 {
		log.Fatal("usage: verify local-cas-root common|rich|sparse|feature count")
	}
	root, kind := os.Args[1], os.Args[2]
	expected, err := strconv.Atoi(os.Args[3])
	if err != nil || expected < 1 || (kind != "rich" && kind != "common" && kind != "sparse" && kind != "feature") {
		log.Fatal("invalid fixture type or count")
	}
	seen := map[string]bool{}
	frames := 0
	rows := bufio.NewScanner(os.Stdin)
	for rows.Scan() {
		row := strings.Split(rows.Text(), "|")
		if len(row) != 6 || seen[row[0]] {
			log.Fatal("invalid or repeated asset row")
		}
		seen[row[0]] = true
		size, err := strconv.ParseInt(row[1], 10, 64)
		if err != nil || size <= 0 || (kind == "sparse" && size <= 32<<30) {
			log.Fatal("wrong fixture size")
		}
		idx, _, err := cmaf.UnmarshalMultiAudioIndex(blob(root, row[2]), size)
		if err != nil || idx.VideoTrack == nil || len(idx.AudioTracks) == 0 || len(idx.Segments(4000)) == 0 {
			log.Fatalf("invalid fixture index: %v", err)
		}
		if kind == "feature" {
			if idx.DurationMS < 7199000 || size < 1<<31 {
				log.Fatal("short feature or missing 64-bit addressing")
			}
			fmt.Printf("duration_ms=%d segments=%d\n", idx.DurationMS, len(idx.Segments(4000)))
		}
		if kind != "rich" {
			continue
		}
		if !bytes.Contains(blob(root, row[3]), []byte("Synthetic captions")) {
			log.Fatal("missing caption")
		}
		if !bytes.HasPrefix(blob(root, row[4]), []byte{0, 1, 0, 0}) {
			log.Fatal("missing TrueType data")
		}
		archive, err := bif.Decode(bytes.NewReader(blob(root, row[5])))
		if err != nil || len(archive.Frames) == 0 {
			log.Fatalf("invalid BIF: %v", err)
		}
		for _, frame := range archive.Frames {
			if _, err := jpeg.Decode(bytes.NewReader(frame.Data)); err != nil {
				log.Fatalf("invalid preview: %v", err)
			}
			frames++
		}
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
	if len(seen) != expected {
		log.Fatalf("verified %d of %d assets", len(seen), expected)
	}
	fmt.Printf("verified=%d fixture=%s decoded_previews=%d\n", len(seen), kind, frames)
}
