package spool

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash/crc32"
	"io"
	"os"

	"github.com/moooyo/goby/internal/library/storagepaths"
)

var (
	// ErrUnavailable indicates spool evidence changed, is corrupt, or cannot be trusted.
	ErrUnavailable = errors.New("scan reconciliation evidence changed or is unavailable")
	// ErrBudget indicates a spool operation exceeded its configured resource budget.
	ErrBudget = errors.New("scan reconciliation evidence exceeds its budget")
)

const (
	ChecksumSize        = crc32.Size
	EntrySize           = 352
	VersionSize         = 80
	IdentitySize        = 144
	HeaderFixed         = 8 + 1 + 4 + 2 + 2 + 2*VersionSize + IdentitySize + 4
	MaxPathBytes        = storagepaths.MaxPathBytes
	MaxRoots            = 256
	MaxHeader           = HeaderFixed + 2*MaxPathBytes + ChecksumSize
	MaxDirectoryEntries = 262144
	WriteBatchEntries   = 64
	ReadBatch           = 64
)

var crc32Table = crc32.MakeTable(crc32.Castagnoli)

// HeaderSize returns the byte size of an encoded directory record header
// (excluding the 4-byte length prefix).
func HeaderSize(rootIDLen, relativeLen int) int {
	return HeaderFixed + rootIDLen + relativeLen + ChecksumSize
}

// Identity stores a directory generation proof. Exported Linux file handles
// include the inode generation, unlike a stat tuple. Unsupported filesystems
// retain the original descriptor instead.
type Identity struct {
	Kind       byte
	MountID    int32
	HandleType int32
	Bytes      string
	Fallback   uint32
}

// Version captures the stat tuple and Linux change time used to detect
// directory or entry modifications between observations.
type Version struct {
	Identity     string
	Mode         os.FileMode
	Size         int64
	MtimeSeconds int64
	MtimeNanos   uint32
	Ctime        int64
}

// DirectoryRecord represents one spooled directory header and its open record file.
type DirectoryRecord struct {
	RootID   string
	Relative string
	Root     Version
	Version  Version
	Identity Identity
	Complete bool
	Count    int
	Ordinal  int
	Offset   int64
	File     *os.File
}

// Entry represents one fixed-width directory entry record stored in a spool file.
type Entry struct {
	Name    string
	Mode    os.FileMode
	Version Version
}

// FileName deterministically hashes a root ID and root-relative directory path
// into a flat 68-byte leaf filename ("<sha256-hex>.dir").
func FileName(rootID, relative string) string {
	hash := sha256.New()
	var length [4]byte
	binary.LittleEndian.PutUint32(length[:], uint32(len(rootID)))
	_, _ = hash.Write(length[:])
	_, _ = hash.Write([]byte(rootID))
	_, _ = hash.Write([]byte(relative))
	return hex.EncodeToString(hash.Sum(nil)) + ".dir"
}

// ValidRawName reports whether name is a valid POSIX directory entry leaf name.
func ValidRawName(name string) bool {
	return storagepaths.ValidRawName(name)
}

// ValidRelativePath validates and slash-normalizes a root-relative path.
func ValidRelativePath(relative string, allowRoot bool) (string, bool) {
	return storagepaths.CanonicalRelative(relative, allowRoot, storagepaths.DefaultMaxRelativeComponents)
}

// PathsOverlap reports whether either path contains the other.
func PathsOverlap(a, b string) bool {
	return storagepaths.Overlap(a, b)
}

// ValidInfo reports whether info carries a valid Linux ctime and file identity.
func ValidInfo(info os.FileInfo) bool {
	return info != nil && FileChangeTime(info) > 0 && FileIdentity(info) != ""
}

// ValidDirectoryInfo reports whether info describes a real non-symlink directory
// with valid change time and file identity.
func ValidDirectoryInfo(info os.FileInfo) bool {
	return ValidInfo(info) && info.IsDir() && info.Mode()&os.ModeSymlink == 0
}

// SameInfo reports whether two FileInfo snapshots represent the same unmodified file.
func SameInfo(before, after os.FileInfo) bool {
	return ValidInfo(before) && ValidInfo(after) && os.SameFile(before, after) &&
		before.Mode() == after.Mode() && before.Size() == after.Size() && before.ModTime().Equal(after.ModTime()) &&
		FileChangeTime(before) == FileChangeTime(after)
}

// VersionFromInfo extracts a spool Version from an os.FileInfo.
func VersionFromInfo(info os.FileInfo) (Version, bool) {
	if !ValidInfo(info) {
		return Version{}, false
	}
	identity := FileIdentity(info)
	if len(identity) > 41 {
		return Version{}, false
	}
	return Version{
		Identity:     identity,
		Mode:         info.Mode(),
		Size:         info.Size(),
		MtimeSeconds: info.ModTime().Unix(),
		MtimeNanos:   uint32(info.ModTime().Nanosecond()),
		Ctime:        FileChangeTime(info),
	}, true
}

// Matches reports whether info has the exact same Version snapshot.
func (version Version) Matches(info os.FileInfo) bool {
	other, valid := VersionFromInfo(info)
	return valid && version == other
}

// IsDirectory reports whether version describes a non-symlink directory.
func (version Version) IsDirectory() bool {
	return version.Mode.IsDir() && version.Mode&os.ModeSymlink == 0
}

// EncodeVersion serializes version into an 80-byte slice.
func EncodeVersion(data []byte, version Version) {
	data[0] = byte(len(version.Identity))
	copy(data[1:42], version.Identity)
	binary.LittleEndian.PutUint32(data[42:46], uint32(version.Mode))
	binary.LittleEndian.PutUint64(data[46:54], uint64(version.Size))
	binary.LittleEndian.PutUint64(data[54:62], uint64(version.MtimeSeconds))
	binary.LittleEndian.PutUint32(data[62:66], version.MtimeNanos)
	binary.LittleEndian.PutUint64(data[66:74], uint64(version.Ctime))
}

// DecodeVersion decodes an 80-byte serialized Version and checks invariants.
func DecodeVersion(data []byte) (Version, error) {
	if len(data) < VersionSize {
		return Version{}, ErrUnavailable
	}
	length := int(data[0])
	if length < 1 || length > 41 {
		return Version{}, ErrUnavailable
	}
	version := Version{
		Identity:     string(data[1 : 1+length]),
		Mode:         os.FileMode(binary.LittleEndian.Uint32(data[42:46])),
		Size:         int64(binary.LittleEndian.Uint64(data[46:54])),
		MtimeSeconds: int64(binary.LittleEndian.Uint64(data[54:62])),
		MtimeNanos:   binary.LittleEndian.Uint32(data[62:66]),
		Ctime:        int64(binary.LittleEndian.Uint64(data[66:74])),
	}
	if version.Ctime <= 0 || version.MtimeNanos >= 1000000000 {
		return Version{}, ErrUnavailable
	}
	return version, nil
}

// EncodeHeader serializes record's header with a trailing CRC32C checksum.
func EncodeHeader(record *DirectoryRecord) []byte {
	data := make([]byte, HeaderSize(len(record.RootID), len(record.Relative)))
	copy(data, "GOBYSP01")
	if record.Complete {
		data[8] = 1
	}
	binary.LittleEndian.PutUint32(data[9:13], uint32(record.Count))
	binary.LittleEndian.PutUint16(data[13:15], uint16(len(record.RootID)))
	binary.LittleEndian.PutUint16(data[15:17], uint16(len(record.Relative)))
	EncodeVersion(data[17:17+VersionSize], record.Root)
	EncodeVersion(data[17+VersionSize:17+2*VersionSize], record.Version)
	identity := data[17+2*VersionSize : 17+2*VersionSize+IdentitySize]
	identity[0], identity[1] = record.Identity.Kind, byte(len(record.Identity.Bytes))
	binary.LittleEndian.PutUint32(identity[2:6], uint32(record.Identity.MountID))
	binary.LittleEndian.PutUint32(identity[6:10], uint32(record.Identity.HandleType))
	binary.LittleEndian.PutUint32(identity[10:14], record.Identity.Fallback)
	copy(identity[14:142], record.Identity.Bytes)
	binary.LittleEndian.PutUint32(data[HeaderFixed-4:HeaderFixed], uint32(record.Ordinal))
	copy(data[HeaderFixed:], record.RootID)
	copy(data[HeaderFixed+len(record.RootID):], record.Relative)
	checksum := crc32.Checksum(data[:len(data)-ChecksumSize], crc32Table)
	binary.LittleEndian.PutUint32(data[len(data)-ChecksumSize:], checksum)
	return data
}

// WriteHeader writes the length-prefixed header at offset 0 of record.File.
func WriteHeader(record *DirectoryRecord) error {
	data := EncodeHeader(record)
	var length [4]byte
	binary.LittleEndian.PutUint32(length[:], uint32(len(data)))
	if _, err := record.File.WriteAt(length[:], 0); err != nil {
		return err
	}
	_, err := record.File.WriteAt(data, 4)
	return err
}

// ReadHeader validates and decodes the length-prefixed header of file,
// verifying file type, CRC32C checksum, version invariants, identity invariants,
// and exact total file size.
func ReadHeader(file *os.File) (*DirectoryRecord, error) {
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, ErrUnavailable
	}
	var length [4]byte
	if _, err := file.ReadAt(length[:], 0); err != nil {
		return nil, err
	}
	size := int(binary.LittleEndian.Uint32(length[:]))
	if size < HeaderFixed+ChecksumSize || size > MaxHeader {
		return nil, ErrUnavailable
	}
	data := make([]byte, size)
	if _, err := file.ReadAt(data, 4); err != nil {
		return nil, err
	}
	checksum := crc32.Checksum(data[:size-ChecksumSize], crc32Table)
	if string(data[:8]) != "GOBYSP01" || data[8] > 1 || checksum != binary.LittleEndian.Uint32(data[size-ChecksumSize:]) {
		return nil, ErrUnavailable
	}
	rootLength, pathLength := int(binary.LittleEndian.Uint16(data[13:15])), int(binary.LittleEndian.Uint16(data[15:17]))
	count := int(binary.LittleEndian.Uint32(data[9:13]))
	if rootLength < 1 || rootLength > MaxPathBytes || pathLength < 1 || pathLength > MaxPathBytes || count > MaxDirectoryEntries || size != HeaderSize(rootLength, pathLength) {
		return nil, ErrUnavailable
	}
	root, err := DecodeVersion(data[17 : 17+VersionSize])
	if err != nil {
		return nil, err
	}
	version, err := DecodeVersion(data[17+VersionSize : 17+2*VersionSize])
	if err != nil || !version.IsDirectory() || !root.IsDirectory() {
		return nil, ErrUnavailable
	}
	identityData := data[17+2*VersionSize : 17+2*VersionSize+IdentitySize]
	identity := Identity{
		Kind:       identityData[0],
		MountID:    int32(binary.LittleEndian.Uint32(identityData[2:6])),
		HandleType: int32(binary.LittleEndian.Uint32(identityData[6:10])),
		Fallback:   binary.LittleEndian.Uint32(identityData[10:14]),
	}
	if identityData[1] > 128 {
		return nil, ErrUnavailable
	}
	identity.Bytes = string(identityData[14 : 14+int(identityData[1])])
	if identity.Kind != 1 && identity.Kind != 2 && identity.Kind != 3 ||
		identity.Kind == 1 && (identity.MountID <= 0 || identity.HandleType <= 0 || identity.Bytes == "") ||
		identity.Kind == 2 && identity.Fallback == 0 {
		return nil, ErrUnavailable
	}
	if info.Size() != int64(4+size)+int64(count)*EntrySize {
		return nil, ErrUnavailable
	}
	record := &DirectoryRecord{
		RootID:   string(data[HeaderFixed : HeaderFixed+rootLength]),
		Relative: string(data[HeaderFixed+rootLength : HeaderFixed+rootLength+pathLength]),
		Root:     root,
		Version:  version,
		Identity: identity,
		Complete: data[8] == 1,
		Count:    count,
		Ordinal:  int(binary.LittleEndian.Uint32(data[HeaderFixed-4 : HeaderFixed])),
		Offset:   int64(4 + size),
		File:     file,
	}
	if identity.Kind == 3 && record.Relative != "." {
		return nil, ErrUnavailable
	}
	if _, valid := ValidRelativePath(record.Relative, true); !valid {
		return nil, ErrUnavailable
	}
	return record, nil
}

// EncodeEntry serializes one fixed-width Entry with a trailing CRC32C checksum.
func EncodeEntry(entry Entry) [EntrySize]byte {
	var data [EntrySize]byte
	binary.LittleEndian.PutUint16(data[:2], uint16(len(entry.Name)))
	copy(data[2:257], entry.Name)
	binary.LittleEndian.PutUint32(data[257:261], uint32(entry.Mode))
	EncodeVersion(data[261:341], entry.Version)
	checksum := crc32.Checksum(data[:EntrySize-ChecksumSize], crc32Table)
	binary.LittleEndian.PutUint32(data[EntrySize-ChecksumSize:], checksum)
	return data
}

// DecodeEntry validates and decodes a fixed-width serialized Entry.
func DecodeEntry(data []byte) (Entry, error) {
	if len(data) != EntrySize {
		return Entry{}, ErrUnavailable
	}
	checksum := crc32.Checksum(data[:EntrySize-ChecksumSize], crc32Table)
	length := int(binary.LittleEndian.Uint16(data[:2]))
	if length < 1 || length > 255 || checksum != binary.LittleEndian.Uint32(data[EntrySize-ChecksumSize:]) {
		return Entry{}, ErrUnavailable
	}
	version, err := DecodeVersion(data[261:341])
	if err != nil {
		return Entry{}, err
	}
	entry := Entry{
		Name:    string(data[2 : 2+length]),
		Mode:    os.FileMode(binary.LittleEndian.Uint32(data[257:261])),
		Version: version,
	}
	if !ValidRawName(entry.Name) || entry.Mode != version.Mode.Type() {
		return Entry{}, ErrUnavailable
	}
	return entry, nil
}

// EntryBatchWriter bounds write scratch independently from directory fanout.
// Individual records retain their checksums and offsets while one write
// publishes up to 22 KiB (64 * 352 bytes).
type EntryBatchWriter struct {
	Writer io.WriterAt
	Offset int64
	Buffer [WriteBatchEntries * EntrySize]byte
	Used   int
}

// Write appends one encoded entry to the batch buffer, flushing when full.
func (writer *EntryBatchWriter) Write(entry [EntrySize]byte) error {
	copy(writer.Buffer[writer.Used:], entry[:])
	writer.Used += len(entry)
	if writer.Used == len(writer.Buffer) {
		return writer.Flush()
	}
	return nil
}

// Flush writes any buffered entries to the underlying WriterAt.
func (writer *EntryBatchWriter) Flush() error {
	if writer.Used == 0 {
		return nil
	}
	written, err := writer.Writer.WriteAt(writer.Buffer[:writer.Used], writer.Offset)
	if err != nil {
		return err
	}
	if written != writer.Used {
		return io.ErrShortWrite
	}
	writer.Offset += int64(written)
	writer.Used = 0
	return nil
}

// Entry reads and decodes the entry at index directly from record.File.
func (record *DirectoryRecord) Entry(index int) (Entry, error) {
	if index < 0 || index >= record.Count {
		return Entry{}, ErrUnavailable
	}
	var data [EntrySize]byte
	if _, err := record.File.ReadAt(data[:], record.Offset+int64(index)*EntrySize); err != nil {
		return Entry{}, err
	}
	return DecodeEntry(data[:])
}

// Lookup binary-searches the sorted entries of record by exact raw name.
func (record *DirectoryRecord) Lookup(name string) (Entry, int, bool, error) {
	return Lookup(name, record.Count, record.Entry)
}

// Lookup binary-searches count sorted entries using read to fetch entry i.
func Lookup(name string, count int, read func(int) (Entry, error)) (Entry, int, bool, error) {
	low, high := 0, count
	for low < high {
		middle := low + (high-low)/2
		entry, err := read(middle)
		if err != nil {
			return Entry{}, 0, false, err
		}
		if entry.Name < name {
			low = middle + 1
		} else {
			high = middle
		}
	}
	if low == count {
		return Entry{}, low, false, nil
	}
	entry, err := read(low)
	return entry, low, err == nil && entry.Name == name, err
}
