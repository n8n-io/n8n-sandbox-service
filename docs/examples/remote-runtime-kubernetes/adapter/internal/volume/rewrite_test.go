// Tests the tar rewrite: safe headers, refusals, counts and the hash check.

package volume

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"testing"
)

type entry struct {
	header tar.Header
	body   string
}

func buildTar(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := tar.NewWriter(&buffer)
	for _, item := range entries {
		header := item.header
		if header.Typeflag == tar.TypeReg {
			header.Size = int64(len(item.body))
		}
		if err := writer.WriteHeader(&header); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write([]byte(item.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := gzip.NewWriter(&buffer)
	if _, err := writer.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

// expectedFor describes data as the request would, with room in the counts.
func expectedFor(data []byte) Expected {
	sum := sha256.Sum256(data)
	return Expected{
		SHA256: hex.EncodeToString(sum[:]), SizeBytes: int64(len(data)),
		MaxEntries: 100, MaxContentBytes: 1 << 20, MaxDecompressedBytes: 1 << 20,
	}
}

func readBack(t *testing.T, data []byte) map[string]tar.Header {
	t.Helper()
	headers := map[string]tar.Header{}
	reader := tar.NewReader(bytes.NewReader(data))
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return headers
		}
		if err != nil {
			t.Fatal(err)
		}
		headers[header.Name] = *header
	}
}

func TestRewriteGivesSafeHeaders(t *testing.T) {
	input := buildTar(t,
		entry{header: tar.Header{Typeflag: tar.TypeDir, Name: "./"}},
		entry{header: tar.Header{Typeflag: tar.TypeDir, Name: "./bin/", Mode: 0o2777, Uid: 1000, Gid: 1000}},
		entry{header: tar.Header{Typeflag: tar.TypeReg, Name: "./bin/setuid", Mode: 0o4755, Uid: 1000}, body: "x"},
		entry{header: tar.Header{Typeflag: tar.TypeReg, Name: "bin/setgid", Mode: 0o2750}, body: "x"},
		entry{header: tar.Header{Typeflag: tar.TypeReg, Name: "private", Mode: 0o600}, body: "x"},
		entry{header: tar.Header{Typeflag: tar.TypeReg, Name: "writable", Mode: 0o666}, body: "x"},
		entry{header: tar.Header{Typeflag: tar.TypeDir, Name: "sticky/", Mode: 0o1777}},
		entry{header: tar.Header{Typeflag: tar.TypeReg, Name: "xattr", Mode: 0o644, PAXRecords: map[string]string{"SCHILY.xattr.security.capability": "cap"}}, body: "x"},
		entry{header: tar.Header{Typeflag: tar.TypeSymlink, Name: "bin/link", Linkname: "setuid", Mode: 0o4777}},
		entry{header: tar.Header{Typeflag: tar.TypeSymlink, Name: "bin/up", Linkname: "../private"}},
	)

	var output bytes.Buffer
	if err := Rewrite(&output, bytes.NewReader(input), expectedFor(input)); err != nil {
		t.Fatal(err)
	}

	headers := readBack(t, output.Bytes())
	want := map[string]int64{
		"bin/": 0o755, "bin/setuid": 0o755, "bin/setgid": 0o755, "private": 0o644,
		"writable": 0o644, "sticky/": 0o755, "xattr": 0o644, "bin/link": 0o777, "bin/up": 0o777,
	}
	if len(headers) != len(want) {
		t.Errorf("entries = %d, want %d: %v", len(headers), len(want), headers)
	}
	for name, mode := range want {
		header, found := headers[name]
		if !found {
			t.Errorf("%s is missing", name)
			continue
		}
		if header.Mode != mode || header.Uid != 0 || header.Gid != 0 || header.Uname != "" || len(header.PAXRecords) != 0 {
			t.Errorf("%s: mode %o, uid %d, gid %d, user %q, records %v", name, header.Mode, header.Uid, header.Gid, header.Uname, header.PAXRecords)
		}
	}
	if headers["bin/link"].Linkname != "setuid" || headers["bin/up"].Linkname != "../private" {
		t.Errorf("link targets changed: %q, %q", headers["bin/link"].Linkname, headers["bin/up"].Linkname)
	}
}

func TestRewriteAddsDirectoriesThatTheTarLeavesOut(t *testing.T) {
	input := buildTar(t,
		entry{header: tar.Header{Typeflag: tar.TypeReg, Name: "a/b/c.txt", Mode: 0o644}, body: "x"},
		entry{header: tar.Header{Typeflag: tar.TypeDir, Name: "a/", Mode: 0o700}},
	)
	var output bytes.Buffer
	if err := Rewrite(&output, bytes.NewReader(input), expectedFor(input)); err != nil {
		t.Fatal(err)
	}
	headers := readBack(t, output.Bytes())
	for _, name := range []string{"a/", "a/b/"} {
		if headers[name].Typeflag != tar.TypeDir || headers[name].Mode != 0o755 {
			t.Errorf("%s: %+v", name, headers[name])
		}
	}
	if len(headers) != 3 {
		t.Errorf("entries = %d, want 3 (the later entry of a/ is not written twice)", len(headers))
	}
}

func TestRewriteReadsGzip(t *testing.T) {
	plain := buildTar(t, entry{header: tar.Header{Typeflag: tar.TypeReg, Name: "file", Mode: 0o600}, body: "content"})
	compressed := gzipBytes(t, plain)
	expected := expectedFor(compressed)

	var output bytes.Buffer
	if err := Rewrite(&output, bytes.NewReader(compressed), expected); err != nil {
		t.Fatal(err)
	}
	if headers := readBack(t, output.Bytes()); headers["file"].Mode != 0o644 {
		t.Errorf("file: %+v", headers["file"])
	}
}

func TestRewriteRefuses(t *testing.T) {
	regular := func(name string) entry {
		return entry{header: tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644}, body: "x"}
	}
	symlink := func(name, target string) entry {
		return entry{header: tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: target}}
	}
	tests := []struct {
		name    string
		entries []entry
	}{
		{"absolute path", []entry{regular("/etc/passwd")}},
		{"parent directory", []entry{regular("../escape")}},
		{"parent directory in the middle", []entry{regular("a/../b")}},
		{"character device", []entry{{header: tar.Header{Typeflag: tar.TypeChar, Name: "null"}}}},
		{"block device", []entry{{header: tar.Header{Typeflag: tar.TypeBlock, Name: "disk"}}}},
		{"fifo", []entry{{header: tar.Header{Typeflag: tar.TypeFifo, Name: "pipe"}}}},
		{"hard link", []entry{regular("a"), {header: tar.Header{Typeflag: tar.TypeLink, Name: "b", Linkname: "a"}}}},
		{"whiteout file", []entry{regular("dir/.wh.file")}},
		{"whiteout directory", []entry{regular(".wh.dir/file")}},
		{"symbolic link without a target", []entry{symlink("link", "")}},
		{"entry inside a symbolic link", []entry{symlink("link", "."), regular("link/file")}},
		{"entry inside a file", []entry{regular("file"), regular("file/inner")}},
		{"file twice", []entry{regular("file"), regular("file")}},
		{"file over a directory", []entry{regular("a/b"), regular("a")}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := buildTar(t, test.entries...)
			err := Rewrite(io.Discard, bytes.NewReader(input), expectedFor(input))
			if !errors.Is(err, ErrRefused) {
				t.Errorf("err = %v, want ErrRefused", err)
			}
		})
	}
}

func TestRewriteKeepsEverySymbolicLinkAndItsTarget(t *testing.T) {
	targets := map[string]string{
		"a/b/link": "../../c/./d", "same": ".", "absolute": "/etc/passwd",
		"a/b/up": "../../../x", "root-up": "..", "dangling": "does/not/exist",
	}
	var entries []entry
	for name, target := range targets {
		entries = append(entries, entry{header: tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: target}})
	}
	input := buildTar(t, entries...)
	var output bytes.Buffer
	if err := Rewrite(&output, bytes.NewReader(input), expectedFor(input)); err != nil {
		t.Fatal(err)
	}
	headers := readBack(t, output.Bytes())
	for name, target := range targets {
		if header := headers[name]; header.Typeflag != tar.TypeSymlink || header.Linkname != target || header.Mode != 0o777 || header.Uid != 0 {
			t.Errorf("%s: %+v, want a link to %q", name, header, target)
		}
	}
}

func TestRewriteHoldsTheTarToItsCounts(t *testing.T) {
	input := buildTar(t,
		entry{header: tar.Header{Typeflag: tar.TypeReg, Name: "a/file", Mode: 0o644}, body: "12345"},
		entry{header: tar.Header{Typeflag: tar.TypeReg, Name: "b", Mode: 0o644}, body: "12345"},
	)
	tests := []struct {
		name   string
		change func(*Expected)
	}{
		{"entries, parents included", func(expected *Expected) { expected.MaxEntries = 2 }},
		{"content bytes", func(expected *Expected) { expected.MaxContentBytes = 9 }},
		{"decompressed bytes", func(expected *Expected) { expected.MaxDecompressedBytes = int64(len(input)) - 1 }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			expected := expectedFor(input)
			test.change(&expected)
			if err := Rewrite(io.Discard, bytes.NewReader(input), expected); !errors.Is(err, ErrRefused) {
				t.Errorf("err = %v, want ErrRefused", err)
			}
		})
	}

	expected := expectedFor(input)
	expected.MaxEntries, expected.MaxContentBytes, expected.MaxDecompressedBytes = 3, 10, int64(len(input))
	if err := Rewrite(io.Discard, bytes.NewReader(input), expected); err != nil {
		t.Errorf("counts that fit: %v", err)
	}
}

func TestRewriteChecksTheBytesAgainstTheRequest(t *testing.T) {
	input := buildTar(t, entry{header: tar.Header{Typeflag: tar.TypeReg, Name: "file", Mode: 0o644}, body: "content"})
	notATar := bytes.Repeat([]byte("this is text, not a tar. "), 100)
	tests := []struct {
		name     string
		data     []byte
		expected Expected
		want     error
	}{
		{"hash of other bytes", input, withSHA(expectedFor(input), expectedFor([]byte("other")).SHA256), ErrMismatch},
		{"size too small", input, withSize(expectedFor(input), int64(len(input))-1), ErrMismatch},
		{"size too big", input, withSize(expectedFor(input), int64(len(input))+1), ErrMismatch},
		{"truncated upload", input[:len(input)/2], expectedFor(input), ErrMismatch},
		{"trailing bytes", append(append([]byte{}, input...), "junk"...), expectedFor(input), ErrMismatch},
		{"not a tar, right hash", notATar, expectedFor(notATar), ErrRefused},
		{"not a tar, wrong hash", []byte("not a tar"), expectedFor([]byte("another")), ErrMismatch},
		{"bad gzip, right hash", []byte{0x1f, 0x8b, 0x00}, expectedFor([]byte{0x1f, 0x8b, 0x00}), ErrRefused},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := Rewrite(io.Discard, bytes.NewReader(test.data), test.expected)
			if !errors.Is(err, test.want) {
				t.Errorf("err = %v, want %v", err, test.want)
			}
		})
	}
}

func withSHA(expected Expected, sha256 string) Expected {
	expected.SHA256 = sha256
	return expected
}

func withSize(expected Expected, size int64) Expected {
	expected.SizeBytes = size
	return expected
}

func TestRewriteReturnsAFailureToWrite(t *testing.T) {
	input := buildTar(t, entry{header: tar.Header{Typeflag: tar.TypeReg, Name: "file", Mode: 0o644}, body: "content"})
	failure := errors.New("registry is down")
	err := Rewrite(failingWriter{failure}, bytes.NewReader(input), expectedFor(input))
	if !errors.Is(err, failure) || errors.Is(err, ErrRefused) {
		t.Errorf("err = %v, want the failure to write", err)
	}
}

type failingWriter struct{ err error }

func (writer failingWriter) Write([]byte) (int, error) { return 0, writer.err }

func TestIsSHA256(t *testing.T) {
	good := hex.EncodeToString(make([]byte, 32))
	for value, want := range map[string]bool{good: true, good[1:]: false, good + "0": false, "G" + good[1:]: false, "A" + good[1:]: false, "": false} {
		if IsSHA256(value) != want {
			t.Errorf("IsSHA256(%q) = %v", value, !want)
		}
	}
}
