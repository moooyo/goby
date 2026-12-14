package ingest

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
)

// The merge cursor emits candidates in path order. A disconnected mount can
// make the entire library appear absent, so don't retain all those paths in
// memory or change any rows before a clean EOF. JSON preserves embedded newlines.
const missingBatch = 2048

type missingPaths struct {
	batch  []string
	file   *os.File
	writer *bufio.Writer
	err    error
}

func (m *missingPaths) close() {
	if m.file != nil {
		_ = m.file.Close()
		_ = os.Remove(m.file.Name())
	}
}

func (m *missingPaths) add(rel string) {
	if m.err != nil {
		return
	}
	if len(m.batch) == missingBatch {
		if m.file == nil {
			m.file, m.err = os.CreateTemp("", "goby-scan-*.jsonl")
			if m.err != nil {
				return
			}
			m.writer = bufio.NewWriterSize(m.file, 64<<10)
		}
		m.err = json.NewEncoder(m.writer).Encode(m.batch)
		clear(m.batch)
		m.batch = m.batch[:0]
	}
	m.batch = append(m.batch, rel)
}

func (m *missingPaths) apply(ctx context.Context, moved map[string]struct{}, mark func([]string) error) error {
	if m.err != nil {
		return m.err
	}
	flush := func(batch []string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		out := batch[:0]
		for _, p := range batch {
			if _, ok := moved[p]; !ok {
				out = append(out, p)
			}
		}
		if len(out) == 0 {
			return nil
		}
		return mark(out)
	}
	if m.file != nil {
		if err := m.writer.Flush(); err != nil {
			return err
		}
		if _, err := m.file.Seek(0, io.SeekStart); err != nil {
			return err
		}
		decoder := json.NewDecoder(m.file)
		var paths []string
		for {
			err := decoder.Decode(&paths)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return err
			}
			if err := flush(paths); err != nil {
				return err
			}
		}
	}
	return flush(m.batch)
}
