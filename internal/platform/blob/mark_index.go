package blob

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// MarkAndSweepPG completes an exact disk-backed mark before allowing any
// deletions. Keep the existing grace, concurrent Put and pin checks. Neither
// PG rows nor a snapshot transaction are held during the storage walk.
func MarkAndSweepPG(ctx context.Context, pool *pgxpool.Pool, store Store, now time.Time, grace time.Duration) (GCResult, error) {
	if pool == nil || store == nil {
		return GCResult{}, errors.New("blob: missing GC dependencies")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	f, err := os.CreateTemp("", "goby-gc-*.marks")
	if err != nil {
		return GCResult{}, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	index := &markIndex{file: f}
	if err := index.build(ctx, pool); err != nil {
		return GCResult{}, fmt.Errorf("blob: build GC marks: %w", err)
	}
	return sweep(ctx, store, index.contains, now, grace)
}

// Prefix offsets bound the search to a single bucket. A fixed-size read
// window also handles arbitrarily skewed prefixes without a per-key Go map.
const markBytes = 32
const marksPerPage = 512

type markIndex struct {
	file         *os.File
	offsets      [65537]int64
	page         [marksPerPage * markBytes]byte
	first, count int64
}

func (m *markIndex) build(ctx context.Context, pool *pgxpool.Pool) error {
	rows, err := pool.Query(ctx, PGLiveBlobKeysQuery+` ORDER BY key COLLATE "C"`)
	if err != nil {
		return err
	}
	defer rows.Close()
	writer := bufio.NewWriterSize(m.file, 128<<10)
	var prev, raw [markBytes]byte
	var key string
	var n int64
	for rows.Next() {
		if err := rows.Scan(&key); err != nil {
			return err
		}
		if !IsValidKey(key) {
			continue
		}
		if _, err := hex.Decode(raw[:], []byte(key)); err != nil {
			return err
		}
		if n > 0 && bytes.Compare(prev[:], raw[:]) > 0 {
			return errors.New("unordered mark input")
		}
		if _, err := writer.Write(raw[:]); err != nil {
			return err
		}
		m.offsets[int(binary.BigEndian.Uint16(raw[:]))+1]++
		prev = raw
		n++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := writer.Flush(); err != nil {
		return err
	}
	for i := 1; i < len(m.offsets); i++ {
		m.offsets[i] += m.offsets[i-1]
	}
	return m.file.Sync()
}

func (m *markIndex) contains(key string) (bool, error) {
	if !IsValidKey(key) {
		return false, ErrInvalidKey
	}
	var raw [markBytes]byte
	if _, err := hex.Decode(raw[:], []byte(key)); err != nil {
		return false, err
	}
	prefix := int(binary.BigEndian.Uint16(raw[:]))
	lo, hi := m.offsets[prefix], m.offsets[prefix+1]
	for lo < hi {
		mid := lo + (hi-lo)/2
		if mid < m.first || mid >= m.first+m.count {
			m.first = mid / marksPerPage * marksPerPage
			m.count = min(marksPerPage, m.offsets[65536]-m.first)
			if _, err := m.file.ReadAt(m.page[:m.count*markBytes], m.first*markBytes); err != nil {
				return false, err
			}
		}
		page := m.page[:m.count*markBytes]
		i := sort.Search(int(m.count), func(i int) bool { return bytes.Compare(page[i*markBytes:(i+1)*markBytes], raw[:]) >= 0 })
		if i == int(m.count) {
			lo = m.first + m.count
			continue
		}
		if bytes.Equal(page[i*markBytes:(i+1)*markBytes], raw[:]) {
			return true, nil
		}
		if i > 0 {
			return false, nil
		}
		hi = m.first
	}
	return false, nil
}
