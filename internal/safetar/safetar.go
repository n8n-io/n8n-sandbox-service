// Package safetar unpacks untrusted tar archives, plain or gzip-compressed, or
// checks them under the same rules without unpacking.
//
// Entry paths must be relative and free of .. components. Hard links, devices,
// FIFOs and sparse files are always refused. Owners, groups and extended
// attributes in the archive are never applied. No entry may go through or
// replace a symbolic link that an earlier entry created; names are compared
// byte for byte, so this holds on case-sensitive file systems only.
package safetar

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"os"
	"path/filepath"
	"strings"
)

var (
	errSymlinksNeedMaxEntries   = errors.New("AllowSymlinks needs MaxEntries")
	errParentDirsNeedMaxEntries = errors.New("CountParentDirectories needs MaxEntries")
)

// ErrInvalid marks an archive that cannot be read, or an entry the policy does
// not accept.
var ErrInvalid = errors.New("invalid archive")

// ErrTooLarge marks an archive with more entries or more file content than the
// policy allows.
var ErrTooLarge = errors.New("archive too large")

// EntryError is a failure at one entry of an archive.
type EntryError struct {
	Name string
	Err  error
}

func (e *EntryError) Error() string { return fmt.Sprintf("entry %q: %v", e.Name, e.Err) }

func (e *EntryError) Unwrap() error { return e.Err }

// Policy is what an archive may hold beyond directories and regular files.
// A cap of 0 means no cap; a negative cap refuses every archive.
type Policy struct {
	// AllowSymlinks accepts links to any non-empty target. It needs
	// MaxEntries, which bounds the memory spent tracking links.
	AllowSymlinks bool
	// LocalSymlinks refuses link targets that are absolute or contain ..,
	// so no link points outside a tree that held no links before. Without
	// it, access the unpacked tree only through an os.Root.
	LocalSymlinks bool
	// KeepExecBit gives a new file 0755 instead of 0644 if the archive marks
	// it executable.
	KeepExecBit bool
	// MaxEntries counts every entry, directories and pax global headers
	// included, and the directories CountParentDirectories counts.
	MaxEntries int
	// MaxBytes counts regular-file content.
	MaxBytes int64
	// MaxDecompressedBytes counts the whole tar stream after decompression:
	// headers, padding and anything after the end of the archive included.
	// It does not bound the compressed input.
	MaxDecompressedBytes int64
	// MaxPathBytes bounds each entry's name and each symbolic link's target.
	// A pax header can carry a name of a megabyte.
	MaxPathBytes int
	// CountParentDirectories counts each parent directory an archive leaves
	// out, which unpacking creates, as an entry: Stats.Entries is then at
	// least the number of directories, files and links the archive makes. It
	// needs MaxEntries, which bounds the memory spent tracking directories.
	CountParentDirectories bool
}

// Stats is what an archive held, up to the first failure.
type Stats struct {
	// Entries counts as MaxEntries does.
	Entries int
	// GlobalHeaders counts the pax global headers, which hold metadata for
	// the whole archive and which Entries counts too.
	GlobalHeaders int
	// Files and Bytes count regular files only.
	Files int
	Bytes int64
	// DecompressedBytes counts as MaxDecompressedBytes does.
	DecompressedBytes int64
}

// Extract unpacks an archive into root, creating parent directories and
// overwriting files as needed. New directories get 0755 and new files 0644,
// less the umask; existing ones keep their mode. The first failure stops the
// unpack and leaves earlier entries in place.
//
// Errors reading the archive wrap ErrInvalid; file-system errors do not.
func Extract(reader io.Reader, root *os.Root, policy Policy) (Stats, error) {
	return unpack(reader, policy, extractor{root})
}

// Validate reads an archive to its end and refuses what Extract would refuse,
// except file-system conflicts, such as a file and a directory with the same
// name.
func Validate(reader io.Reader, policy Policy) (Stats, error) {
	return unpack(reader, policy, validator{})
}

type sink interface {
	mkdir(name string) error
	file(name string, perm os.FileMode, content io.Reader) (int64, error)
	symlink(target, name string) error
}

func unpack(reader io.Reader, policy Policy, entrySink sink) (Stats, error) {
	var stats Stats
	if policy.MaxEntries < 0 || policy.MaxBytes < 0 || policy.MaxDecompressedBytes < 0 || policy.MaxPathBytes < 0 {
		return stats, fmt.Errorf("%w: negative cap", ErrTooLarge)
	}
	if policy.AllowSymlinks && policy.MaxEntries == 0 {
		return stats, errSymlinksNeedMaxEntries
	}
	if policy.CountParentDirectories && policy.MaxEntries == 0 {
		return stats, errParentDirsNeedMaxEntries
	}
	src, err := gunzipIfCompressed(reader)
	if err != nil {
		return stats, invalid(err)
	}
	src = &cappedReader{reader: src, max: policy.MaxDecompressedBytes, read: &stats.DecompressedBytes}
	tr := tar.NewReader(src)
	links := symlinks{}
	dirs := newDirectories()
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			// The tar ends before the gzip stream does: reading on to the end is
			// what checks the gzip footer.
			if _, err := io.Copy(io.Discard, src); err != nil {
				return stats, invalid(err)
			}
			return stats, nil
		}
		if err != nil {
			return stats, invalid(err)
		}
		if policy.MaxEntries > 0 && stats.Entries >= policy.MaxEntries {
			return stats, fmt.Errorf("%w: more than %d entries", ErrTooLarge, policy.MaxEntries)
		}

		// A pax global header holds metadata for the whole archive, not a file.
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			stats.Entries++
			stats.GlobalHeaders++
			continue
		}

		name := hdr.Name
		if err := check(hdr, policy, links); err != nil {
			return stats, &EntryError{Name: name, Err: err}
		}
		if policy.CountParentDirectories {
			cleaned := filepath.Clean(name)
			missing := dirs.missingParents(cleaned)
			if stats.Entries+missing >= policy.MaxEntries {
				return stats, fmt.Errorf("%w: more than %d entries", ErrTooLarge, policy.MaxEntries)
			}
			dirs.add(cleaned, hdr.Typeflag)
			stats.Entries += missing
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := entrySink.mkdir(name); err != nil {
				return stats, &EntryError{Name: name, Err: err}
			}
		case tar.TypeReg:
			// Subtracting keeps the sum from overflowing.
			if policy.MaxBytes > 0 && hdr.Size > policy.MaxBytes-stats.Bytes {
				return stats, &EntryError{Name: name, Err: fmt.Errorf("%w: files exceed %d bytes", ErrTooLarge, policy.MaxBytes)}
			}
			bytesWritten, err := entrySink.file(name, filePerm(hdr, policy), entryReader{tr})
			if err != nil {
				return stats, &EntryError{Name: name, Err: err}
			}
			stats.Files++
			stats.Bytes += bytesWritten
		case tar.TypeSymlink:
			if err := entrySink.symlink(hdr.Linkname, name); err != nil {
				return stats, &EntryError{Name: name, Err: err}
			}
			links.add(filepath.Clean(name))
		}
		stats.Entries++
	}
}

func check(hdr *tar.Header, policy Policy, links symlinks) error {
	name := hdr.Name
	if !filepath.IsLocal(name) || hasDotDot(name) {
		return fmt.Errorf("%w: path must be relative and must not contain a .. element", ErrInvalid)
	}
	if policy.MaxPathBytes > 0 && (len(name) > policy.MaxPathBytes || hdr.Typeflag == tar.TypeSymlink && len(hdr.Linkname) > policy.MaxPathBytes) {
		return fmt.Errorf("%w: path and link target must not be longer than %d bytes", ErrInvalid, policy.MaxPathBytes)
	}
	// The reader hands pax sparse files over as regular ones and fills their
	// holes with zeros the archive does not carry. Refusing them keeps what is
	// written to what the archive holds.
	for key := range hdr.PAXRecords {
		if strings.HasPrefix(key, "GNU.sparse.") {
			return fmt.Errorf("%w: sparse files are not allowed", ErrInvalid)
		}
	}

	switch {
	case hdr.Typeflag == tar.TypeDir, hdr.Typeflag == tar.TypeReg:
	case hdr.Typeflag == tar.TypeSymlink && policy.AllowSymlinks:
		if hdr.Linkname == "" {
			return fmt.Errorf("%w: symbolic link target must not be empty", ErrInvalid)
		}
		if policy.LocalSymlinks && (!filepath.IsLocal(hdr.Linkname) || hasDotDot(hdr.Linkname)) {
			return fmt.Errorf("%w: symbolic link target must be relative and must not contain a .. element", ErrInvalid)
		}
	case policy.AllowSymlinks:
		return fmt.Errorf("%w: only regular files, directories and symbolic links are allowed", ErrInvalid)
	default:
		return fmt.Errorf("%w: only regular files and directories are allowed", ErrInvalid)
	}

	// Validate cannot tell where such a link points.
	if links.crosses(filepath.Clean(name)) {
		return fmt.Errorf("%w: path must not go through or replace a symbolic link from the archive", ErrInvalid)
	}
	return nil
}

func hasDotDot(name string) bool {
	for part := range strings.SplitSeq(name, "/") {
		if part == ".." {
			return true
		}
	}
	return false
}

func filePerm(hdr *tar.Header, policy Policy) os.FileMode {
	if policy.KeepExecBit && hdr.Mode&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

// symlinks holds FNV-1a hashes of the cleaned paths of the links an archive
// created, so memory does not grow with name length. A collision can only
// refuse an entry.
type symlinks map[uint64]struct{}

const (
	fnvOffset = 14695981039346656037
	fnvPrime  = 1099511628211
)

// crosses reports whether the cleaned path name is a link in s or lies under
// one.
func (s symlinks) crosses(name string) bool {
	if len(s) == 0 {
		return false
	}
	hash := uint64(fnvOffset)
	for index := range len(name) {
		// hash is the hash of name[:index].
		if name[index] == filepath.Separator {
			if _, ok := s[hash]; ok {
				return true
			}
		}
		hash = (hash ^ uint64(name[index])) * fnvPrime
	}
	_, ok := s[hash]
	return ok
}

func (s symlinks) add(name string) {
	hash := uint64(fnvOffset)
	for index := range len(name) {
		hash = (hash ^ uint64(name[index])) * fnvPrime
	}
	s[hash] = struct{}{}
}

// directories holds hashes of the cleaned paths of the directories an archive
// makes, listed or left out. A collision undercounts, so the hash is seeded
// per archive: unlike FNV, collisions cannot be computed in advance.
type directories struct {
	seed   maphash.Seed
	hashes map[uint64]struct{}
}

func newDirectories() directories {
	return directories{seed: maphash.MakeSeed(), hashes: map[uint64]struct{}{}}
}

// walk calls parent with the hash of each parent directory of the cleaned
// path name, shallowest first, and returns the hash of name.
func (d directories) walk(name string, parent func(hash uint64)) uint64 {
	var hash maphash.Hash
	hash.SetSeed(d.seed)
	written := 0
	for index := range len(name) {
		if name[index] == filepath.Separator {
			hash.WriteString(name[written:index])
			written = index
			parent(hash.Sum64())
		}
	}
	hash.WriteString(name[written:])
	return hash.Sum64()
}

// missingParents counts the parent directories of the cleaned path name that
// are not in d.
func (d directories) missingParents(name string) int {
	missing := 0
	d.walk(name, func(hash uint64) {
		if _, ok := d.hashes[hash]; !ok {
			missing++
		}
	})
	return missing
}

// add records the parent directories of the cleaned path name, and name
// itself if typeflag says it is a directory.
func (d directories) add(name string, typeflag byte) {
	own := d.walk(name, func(hash uint64) { d.hashes[hash] = struct{}{} })
	if typeflag == tar.TypeDir {
		d.hashes[own] = struct{}{}
	}
}

// gunzipIfCompressed returns a reader that decompresses reader when it starts with
// the gzip magic bytes, and reader's bytes unchanged otherwise.
func gunzipIfCompressed(reader io.Reader) (io.Reader, error) {
	br := bufio.NewReader(reader)
	if magic, err := br.Peek(2); err == nil && magic[0] == 0x1f && magic[1] == 0x8b {
		return gzip.NewReader(br)
	}
	return br, nil
}

// entryReader marks errors reading an entry's content as an invalid archive,
// so a truncated or corrupt body is told apart from a failed write.
type entryReader struct {
	tr *tar.Reader
}

func (e entryReader) Read(policy []byte) (int, error) {
	bytesRead, err := e.tr.Read(policy)
	if err != nil && !errors.Is(err, io.EOF) {
		err = invalid(err)
	}
	return bytesRead, err
}

// invalid marks a read error as an invalid archive, unless
// MaxDecompressedBytes caused it.
func invalid(err error) error {
	if errors.Is(err, ErrTooLarge) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrInvalid, err)
}

// cappedReader counts what it hands out into read, and fails past max unless
// max is 0.
type cappedReader struct {
	reader io.Reader
	max    int64
	read   *int64
	err    error
}

func (c *cappedReader) Read(policy []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	// One byte past the cap tells a stream of exactly max bytes from a longer
	// one.
	if left := c.max - *c.read; c.max > 0 && left < int64(len(policy)) {
		policy = policy[:left+1]
	}
	bytesRead, err := c.reader.Read(policy)
	if left := c.max - *c.read; c.max > 0 && int64(bytesRead) > left {
		*c.read = c.max
		c.err = fmt.Errorf("%w: more than %d bytes decompressed", ErrTooLarge, c.max)
		return int(left), c.err
	}
	*c.read += int64(bytesRead)
	return bytesRead, err
}

// extractor uses names as the archive gives them: cleaning them would change
// what the file system makes of a regular file named "x/".
type extractor struct {
	root *os.Root
}

func (x extractor) mkdir(name string) error {
	return x.root.MkdirAll(name, 0o755)
}

func (x extractor) file(name string, perm os.FileMode, content io.Reader) (int64, error) {
	if err := x.mkdirParent(name); err != nil {
		return 0, err
	}
	file, err := x.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return 0, err
	}
	bytesCopied, err := io.Copy(file, content)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return bytesCopied, err
}

func (x extractor) symlink(target, name string) error {
	if err := x.mkdirParent(name); err != nil {
		return err
	}
	return x.root.Symlink(target, name)
}

func (x extractor) mkdirParent(name string) error {
	if dir := filepath.Dir(name); dir != "." {
		return x.root.MkdirAll(dir, 0o755)
	}
	return nil
}

type validator struct{}

func (validator) mkdir(string) error { return nil }

func (validator) file(_ string, _ os.FileMode, content io.Reader) (int64, error) {
	return io.Copy(io.Discard, content)
}

func (validator) symlink(string, string) error { return nil }
