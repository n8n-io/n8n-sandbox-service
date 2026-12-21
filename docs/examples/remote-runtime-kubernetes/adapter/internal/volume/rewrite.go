// Rewrites the tar of a volume into a tar that is safe to mount: it checks the
// SHA-256, the size and the counts, and gives every entry a safe owner and mode.

package volume

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
)

var (
	// ErrRefused means the tar holds something that the adapter does not keep,
	// is bigger than its counts, or is not a tar.
	ErrRefused = errors.New("volume refused")
	// ErrMismatch means the bytes are not the volume that the request names.
	ErrMismatch = errors.New("volume data does not match its SHA-256 or size")

	// errNotTar marks a read or parse failure, as opposed to a tar that is
	// unsafe or a failure to write.
	errNotTar = errors.New("not a valid tar")
	// errTooBig is a tar that is bigger than the decompressed_bytes of its counts.
	errTooBig = errors.New("the tar is bigger than its decompressed_bytes")
)

// Expected is what the request says about the volume.
type Expected struct {
	SHA256 string
	// SizeBytes is the size of the bytes as sent, compressed or not.
	SizeBytes int64
	// The counts bound the tar after decompression, as the contract asks.
	MaxEntries           int64
	MaxContentBytes      int64
	MaxDecompressedBytes int64
}

const (
	// Image volumes show the owner and the mode of the tar, and no mount has
	// nosuid or nodev. So every entry gets one of these modes, owned by root:
	// the sandbox user cannot write it, and no setuid, setgid or sticky bit stays.
	directoryMode      = 0o755
	executableFileMode = 0o755
	plainFileMode      = 0o644
	symlinkMode        = 0o777

	// An image layer reads a path with this name prefix as "delete that path".
	whiteoutPrefix = ".wh."
)

var gzipMagic = []byte{0x1f, 0x8b}

// Rewrite reads the volume from source, a tar that may be gzip-compressed, and
// writes a tar with safe headers to destination. It reads source to its end,
// so bytes that do not match the SHA-256 show even after the tar ended. It
// returns ErrMismatch for bytes that are not the volume, and ErrRefused for a
// tar that the adapter does not keep. Any other error is a failure to read
// source or to write destination.
func Rewrite(destination io.Writer, source io.Reader, expected Expected) error {
	hasher := sha256.New()
	counted := &sizeLimitedReader{reader: io.TeeReader(source, hasher), remaining: expected.SizeBytes}
	buffered := bufio.NewReader(counted)

	rewriteErr := rewriteVolume(destination, buffered, expected)
	if rewriteErr != nil && !errors.Is(rewriteErr, errNotTar) {
		return rewriteErr
	}
	// Data that does not match comes before a tar that does not parse: a
	// truncated upload is the usual cause of both.
	if _, err := io.Copy(io.Discard, buffered); err != nil {
		return fmt.Errorf("read volume: %w", err)
	}
	if counted.remaining != 0 || hex.EncodeToString(hasher.Sum(nil)) != expected.SHA256 {
		return ErrMismatch
	}
	if rewriteErr != nil {
		return fmt.Errorf("%w: %w", ErrRefused, rewriteErr)
	}
	return nil
}

// rewriteVolume unpacks the gzip layer, if there is one, and rewrites the tar.
func rewriteVolume(destination io.Writer, buffered *bufio.Reader, expected Expected) error {
	var source io.Reader = buffered
	magic, err := buffered.Peek(len(gzipMagic))
	if err != nil && !errors.Is(err, io.EOF) {
		return notTar(err)
	}
	if bytes.Equal(magic, gzipMagic) {
		gzipReader, err := gzip.NewReader(buffered)
		if err != nil {
			return notTar(err)
		}
		source = gzipReader
	}
	return rewriteTar(destination, &tarSource{reader: source, remaining: expected.MaxDecompressedBytes}, expected)
}

// rewriteTar copies the entries of the tar from source to destination with
// safe headers. A parent directory that the tar leaves out gets an entry too.
func rewriteTar(destination io.Writer, source io.Reader, expected Expected) error {
	reader := tar.NewReader(source)
	writer := tar.NewWriter(destination)
	entryTypesByPath := map[string]byte{}
	var entries, contentBytes int64

	writeEntry := func(header *tar.Header) error {
		entries++
		if entries > expected.MaxEntries {
			return fmt.Errorf("%w: more than %d entries", ErrRefused, expected.MaxEntries)
		}
		return writer.WriteHeader(header)
	}

	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return notTar(err)
		}
		if header.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name, err := cleanName(header.Name)
		if err != nil {
			return err
		}
		if name == "." {
			continue
		}

		for _, parent := range parentsOf(name) {
			switch entryTypesByPath[parent] {
			case 0:
				entryTypesByPath[parent] = tar.TypeDir
				if err := writeEntry(&tar.Header{Typeflag: tar.TypeDir, Name: parent + "/", Mode: directoryMode}); err != nil {
					return err
				}
			case tar.TypeDir:
			default:
				return fmt.Errorf("%w: %q is inside a file or a symbolic link", ErrRefused, name)
			}
		}

		if previous, seen := entryTypesByPath[name]; seen {
			if previous == tar.TypeDir && header.Typeflag == tar.TypeDir {
				continue
			}
			return fmt.Errorf("%w: %q appears twice", ErrRefused, name)
		}
		entryTypesByPath[name] = header.Typeflag

		safe := &tar.Header{Typeflag: header.Typeflag, Name: name, ModTime: header.ModTime}
		switch header.Typeflag {
		case tar.TypeDir:
			safe.Name, safe.Mode = name+"/", directoryMode
		case tar.TypeReg:
			safe.Mode, safe.Size = plainFileMode, header.Size
			if header.Mode&0o111 != 0 {
				safe.Mode = executableFileMode
			}
			contentBytes += header.Size
			if contentBytes > expected.MaxContentBytes {
				return fmt.Errorf("%w: more than %d bytes of file content", ErrRefused, expected.MaxContentBytes)
			}
		case tar.TypeSymlink:
			// The target stays as it is: it resolves in the sandbox, not here.
			if header.Linkname == "" {
				return fmt.Errorf("%w: the symbolic link %q has no target", ErrRefused, name)
			}
			safe.Mode, safe.Linkname = symlinkMode, header.Linkname
		default:
			return fmt.Errorf("%w: %q is not a directory, a file or a symbolic link", ErrRefused, name)
		}

		if err := writeEntry(safe); err != nil {
			return err
		}
		if header.Typeflag == tar.TypeReg {
			if _, err := io.CopyN(writer, reader, header.Size); err != nil {
				return err
			}
		}
	}
	return writer.Close()
}

// cleanName refuses an absolute path, a ".." element and a whiteout name, and
// returns the path without "./" and without a trailing slash. The root is ".".
func cleanName(name string) (string, error) {
	if strings.HasPrefix(name, "/") {
		return "", fmt.Errorf("%w: %q is an absolute path", ErrRefused, name)
	}
	for element := range strings.SplitSeq(name, "/") {
		if element == ".." {
			return "", fmt.Errorf("%w: %q leaves the volume", ErrRefused, name)
		}
		if strings.HasPrefix(element, whiteoutPrefix) {
			return "", fmt.Errorf("%w: %q is a whiteout name", ErrRefused, name)
		}
	}
	return path.Clean(name), nil
}

// parentsOf lists the directories above name, the top one first.
func parentsOf(name string) []string {
	var parents []string
	for directory := path.Dir(name); directory != "."; directory = path.Dir(directory) {
		parents = append([]string{directory}, parents...)
	}
	return parents
}

func notTar(err error) error {
	if errors.Is(err, errNotTar) {
		return err
	}
	return fmt.Errorf("%w: %w", errNotTar, err)
}

// sizeLimitedReader fails with ErrMismatch when more than the expected bytes
// come. remaining is 0 at the end when exactly that many came.
type sizeLimitedReader struct {
	reader    io.Reader
	remaining int64
}

func (limited *sizeLimitedReader) Read(buffer []byte) (int, error) {
	count, err := limited.reader.Read(buffer)
	limited.remaining -= int64(count)
	if limited.remaining < 0 {
		return count, ErrMismatch
	}
	return count, err
}

// tarSource limits the decompressed tar, and marks every read failure as
// errNotTar, so that a failure to write is not taken for one. It gives the
// bytes up to the limit, and fails on the read after that if more come.
type tarSource struct {
	reader    io.Reader
	remaining int64
	exceeded  bool
}

func (source *tarSource) Read(buffer []byte) (int, error) {
	if source.exceeded {
		return 0, notTar(errTooBig)
	}
	// One byte more than the limit shows that the tar is bigger.
	buffer = buffer[:min(int64(len(buffer)), source.remaining+1)]
	count, err := source.reader.Read(buffer)
	if int64(count) > source.remaining {
		source.exceeded = true
		count = int(source.remaining)
	}
	source.remaining -= int64(count)
	if err != nil && !errors.Is(err, io.EOF) {
		return count, notTar(err)
	}
	return count, err
}
