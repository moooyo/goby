package spool

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

type testBatchWrite struct {
	offset int64
	data   []byte
}

type testBatchWriter struct {
	writes []testBatchWrite
	short  bool
	err    error
}

func (w *testBatchWriter) WriteAt(data []byte, offset int64) (int, error) {
	w.writes = append(w.writes, testBatchWrite{offset: offset, data: append([]byte(nil), data...)})
	if w.err != nil {
		return 0, w.err
	}
	if w.short {
		return len(data) - 1, nil
	}
	return len(data), nil
}

type testReadSource struct {
	data  []byte
	reads int
	bytes int
	short bool
	err   error
}

func (s *testReadSource) ReadAt(data []byte, offset int64) (int, error) {
	s.reads++
	s.bytes += len(data)
	if s.err != nil {
		return 0, s.err
	}
	if s.short {
		return copy(data[:len(data)-1], s.data[offset:]), nil
	}
	return bytes.NewReader(s.data).ReadAt(data, offset)
}

func makeTestEntries(names []string, offset int) *testReadSource {
	source := &testReadSource{data: make([]byte, offset)}
	for index, name := range names {
		data := EncodeEntry(Entry{
			Name: name,
			Version: Version{
				Identity:     fmt.Sprintf("1:%d", index),
				Size:         int64(index),
				Ctime:        1,
				MtimeSeconds: 1,
			},
		})
		source.data = append(source.data, data[:]...)
	}
	return source
}

func TestVersionEncodeDecodeAndRejectsInvalid(t *testing.T) {
	orig := Version{
		Identity:     "2049:987654",
		Mode:         os.ModeDir | 0o755,
		Size:         4096,
		MtimeSeconds: 1700000000,
		MtimeNanos:   999999999,
		Ctime:        1700000000123456789,
	}
	var buf [VersionSize]byte
	EncodeVersion(buf[:], orig)
	got, err := DecodeVersion(buf[:])
	if err != nil || got != orig {
		t.Fatalf("DecodeVersion roundtrip = (%+v, %v), want %+v", got, err, orig)
	}
	if !got.IsDirectory() {
		t.Fatal("IsDirectory() = false for directory version")
	}

	// Zero identity length
	bad := buf
	bad[0] = 0
	if _, err := DecodeVersion(bad[:]); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("zero identity length err = %v, want ErrUnavailable", err)
	}
	// Oversized identity length
	bad = buf
	bad[0] = 42
	if _, err := DecodeVersion(bad[:]); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("oversized identity length err = %v, want ErrUnavailable", err)
	}
	// Invalid mtimeNanos
	bad = buf
	EncodeVersion(bad[:], Version{Identity: "1:1", Ctime: 1, MtimeNanos: 1_000_000_000})
	if _, err := DecodeVersion(bad[:]); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("invalid mtimeNanos err = %v, want ErrUnavailable", err)
	}
	// Zero ctime
	bad = buf
	EncodeVersion(bad[:], Version{Identity: "1:1", Ctime: 0})
	if _, err := DecodeVersion(bad[:]); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("zero ctime err = %v, want ErrUnavailable", err)
	}
	// Short buffer
	if _, err := DecodeVersion(buf[:10]); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("short buffer err = %v, want ErrUnavailable", err)
	}
}

func TestEntryEncodeDecodeAndCorruption(t *testing.T) {
	orig := Entry{
		Name: "Film-001.mkv",
		Mode: 0,
		Version: Version{
			Identity:     "1:42",
			Mode:         0o644,
			Size:         1024,
			MtimeSeconds: 100,
			MtimeNanos:   50,
			Ctime:        1000,
		},
	}
	encoded := EncodeEntry(orig)
	got, err := DecodeEntry(encoded[:])
	if err != nil || got != orig {
		t.Fatalf("DecodeEntry roundtrip = (%+v, %v), want %+v", got, err, orig)
	}
	// Flip checksum bit
	corrupt := encoded
	corrupt[EntrySize-1] ^= 0x80
	if _, err := DecodeEntry(corrupt[:]); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("corrupt checksum err = %v, want ErrUnavailable", err)
	}
	// Wrong slice length
	if _, err := DecodeEntry(encoded[:EntrySize-1]); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("short entry err = %v, want ErrUnavailable", err)
	}
	// Mode mismatch between entry.Mode and version.Mode.Type()
	badMode := orig
	badMode.Mode = os.ModeDir
	mismatched := EncodeEntry(badMode)
	if _, err := DecodeEntry(mismatched[:]); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("mode mismatch err = %v, want ErrUnavailable", err)
	}
}

func TestFileNameDeterministicAndDistinct(t *testing.T) {
	a := FileName("root", "a/b")
	b := FileName("roota", "/b")
	if len(a) != 68 || !strings.HasSuffix(a, ".dir") {
		t.Fatalf("unexpected FileName format: %q", a)
	}
	if a == b {
		t.Fatal("FileName collided across rootID/relative boundary")
	}
	if a != FileName("root", "a/b") {
		t.Fatal("FileName is not deterministic")
	}
}

func TestEntryBatchWriterPreservesBytesAndOffsets(t *testing.T) {
	for _, count := range []int{0, 1, 63, 64, 65, 128, 135} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			dest := &testBatchWriter{}
			writer := EntryBatchWriter{Writer: dest, Offset: 97}
			var expected []byte
			for index := 0; index < count; index++ {
				var entry [EntrySize]byte
				for pos := range entry {
					entry[pos] = byte(index + pos)
				}
				expected = append(expected, entry[:]...)
				if err := writer.Write(entry); err != nil {
					t.Fatal(err)
				}
			}
			if err := writer.Flush(); err != nil {
				t.Fatal(err)
			}
			if err := writer.Flush(); err != nil {
				t.Fatal(err)
			}
			if want := (count + WriteBatchEntries - 1) / WriteBatchEntries; len(dest.writes) != want {
				t.Fatalf("entry writes = %d, want %d", len(dest.writes), want)
			}
			var actual []byte
			for _, written := range dest.writes {
				if written.offset != 97+int64(len(actual)) || len(written.data) > len(writer.Buffer) || len(written.data)%EntrySize != 0 {
					t.Fatalf("invalid bounded write at %d with %d bytes", written.offset, len(written.data))
				}
				actual = append(actual, written.data...)
			}
			if !bytes.Equal(actual, expected) || writer.Offset != 97+int64(len(expected)) || writer.Used != 0 {
				t.Fatal("batching changed entry bytes or final write position")
			}
		})
	}
}

func TestEntryBatchWriterRejectsShortAndFailedWrites(t *testing.T) {
	failure := errors.New("entry write failed")
	for _, scenario := range []struct {
		name  string
		short bool
		err   error
		want  error
	}{{"short write", true, nil, io.ErrShortWrite}, {"write failure", false, failure, failure}} {
		for _, count := range []int{1, WriteBatchEntries} {
			t.Run(scenario.name+"/"+strconv.Itoa(count), func(t *testing.T) {
				dest := &testBatchWriter{short: scenario.short, err: scenario.err}
				writer := EntryBatchWriter{Writer: dest, Offset: 97}
				var err error
				for index := 0; index < count && err == nil; index++ {
					err = writer.Write([EntrySize]byte{})
				}
				if err == nil {
					err = writer.Flush()
				}
				if !errors.Is(err, scenario.want) || len(dest.writes) != 1 || writer.Offset != 97 {
					t.Fatalf("failed write advanced accepted position: offset=%d writes=%d err=%v", writer.Offset, len(dest.writes), err)
				}
			})
		}
	}
}

func TestEntryBlockReaderEligibilityAndLookups(t *testing.T) {
	for _, tc := range []struct {
		count    int
		eligible bool
	}{{16, false}, {17, true}, {1024, true}, {1025, false}} {
		if got := EntryCacheEligible(tc.count); got != tc.eligible {
			t.Fatalf("EntryCacheEligible(%d) = %v, want %v", tc.count, got, tc.eligible)
		}
	}

	names := []string{"a\xff", "a\xfe", "a�", `a\b`, "line\nbreak", strings.Repeat("n", 255)}
	sort.Strings(names)
	source := makeTestEntries(names, 97)
	reader := EntryBlockReader{Source: source, Offset: 97, Count: len(names)}
	for index, name := range names {
		entry, pos, found, err := Lookup(name, len(names), reader.Entry)
		if err != nil || !found || pos != index || entry.Name != name {
			t.Fatalf("cached raw name %q changed: (%+v, %d, %v, %v)", name, entry, pos, found, err)
		}
	}
	if _, err := reader.Entry(-1); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("negative index err = %v, want ErrUnavailable", err)
	}
	if _, err := reader.Entry(len(names)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("out-of-bounds index err = %v, want ErrUnavailable", err)
	}
}

func TestEntryBlockReaderRejectsFailedRefillsAndCorruption(t *testing.T) {
	failure := errors.New("read failed")
	for _, tc := range []struct {
		name  string
		short bool
		err   error
		want  error
	}{{"short", true, nil, io.ErrUnexpectedEOF}, {"error", false, failure, failure}} {
		t.Run(tc.name, func(t *testing.T) {
			source := makeTestEntries([]string{"first", "second"}, 97)
			source.short, source.err = tc.short, tc.err
			reader := EntryBlockReader{Source: source, Offset: 97, Count: 2}
			if _, err := reader.Entry(0); !errors.Is(err, tc.want) {
				t.Fatalf("failed refill err = %v, want %v", err, tc.want)
			}
			source.short, source.err = false, nil
			entry, err := reader.Entry(1)
			if err != nil || entry.Name != "second" || source.reads != 2 {
				t.Fatalf("recovery after failed refill = (%+v, reads=%d, err=%v)", entry, source.reads, err)
			}
		})
	}

	source := makeTestEntries([]string{"first", "second"}, 97)
	source.data[97+EntrySize-1] ^= 0x80
	reader := EntryBlockReader{Source: source, Offset: 97, Count: 2}
	if _, err := reader.Entry(0); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("corrupt record err = %v, want ErrUnavailable", err)
	}
}

func TestEntryBlockReaderReducesReadsAndConcurrentIndependentReaders(t *testing.T) {
	const count = ReadCacheMaxEntries
	names := make([]string, count)
	for index := range names {
		names[index] = fmt.Sprintf("Film-%05d.mp4", index)
	}
	cachedSource := makeTestEntries(names, 97)
	directSource := &testReadSource{data: cachedSource.data}
	reader := EntryBlockReader{Source: cachedSource, Offset: 97, Count: count}
	direct := func(index int) (Entry, error) {
		var data [EntrySize]byte
		if _, err := directSource.ReadAt(data[:], 97+int64(index)*EntrySize); err != nil {
			return Entry{}, err
		}
		return DecodeEntry(data[:])
	}
	for visit := 0; visit < count; visit++ {
		index := visit * 4051 % count
		cached, cPos, cFound, cErr := Lookup(names[index], count, reader.Entry)
		fresh, fPos, fFound, fErr := Lookup(names[index], count, direct)
		if cErr != nil || fErr != nil || cached != fresh || cPos != fPos || !cFound || !fFound || cPos != index {
			t.Fatalf("cached binary search changed member %d", index)
		}
	}
	if cachedSource.reads*5 >= directSource.reads*4 {
		t.Fatalf("bounded cache did not reduce reads by 20%%: cached=%d direct=%d", cachedSource.reads, directSource.reads)
	}

	// Verify independent readers over shared immutable bytes are race-free.
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			r := EntryBlockReader{Source: bytes.NewReader(cachedSource.data), Offset: 97, Count: count}
			for i := 0; i < 64; i++ {
				idx := (seed*13 + i*37) % count
				entry, pos, found, err := Lookup(names[idx], count, r.Entry)
				if err != nil || !found || pos != idx || entry.Name != names[idx] {
					t.Errorf("concurrent lookup failed for %d: %v", idx, err)
				}
			}
		}(g)
	}
	wg.Wait()
}
