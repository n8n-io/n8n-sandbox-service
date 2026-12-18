package daemon

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func TestHandleFileCopyRejectsNestedDestination(t *testing.T) {
	base := tempBaseDir(t)
	srcDir := filepath.Join(base, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write src file: %v", err)
	}

	err := HandleFileCopy(srcDir, filepath.Join(srcDir, "child"), FileCopyOptions{Recursive: true})
	if err == nil {
		t.Fatal("expected error when copying directory into its own subtree")
	}
	if !strings.Contains(err.Error(), "destination must not be inside source directory") {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, statErr := os.Stat(filepath.Join(srcDir, "child")); !os.IsNotExist(statErr) {
		t.Fatalf("destination directory should not be created, stat err: %v", statErr)
	}
}

func TestHandleFileMoveRejectsNestedDestination(t *testing.T) {
	base := tempBaseDir(t)
	srcDir := filepath.Join(base, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write src file: %v", err)
	}

	err := HandleFileMove(srcDir, filepath.Join(srcDir, "child"), FileMoveOptions{})
	if err == nil {
		t.Fatal("expected error when moving directory into its own subtree")
	}
	if !strings.Contains(err.Error(), "destination must not be inside source directory") {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, statErr := os.Stat(filepath.Join(srcDir, "a.txt")); statErr != nil {
		t.Fatalf("source should remain untouched, stat err: %v", statErr)
	}
}

type tarEntry struct {
	hdr  tar.Header
	body string
}

func tarFile(name, body string) tarEntry {
	return tarEntry{hdr: tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644}, body: body}
}

func buildTar(tb testing.TB, entries ...tarEntry) []byte {
	tb.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, entry := range entries {
		hdr := entry.hdr
		hdr.Size = int64(len(entry.body))
		if err := tw.WriteHeader(&hdr); err != nil {
			tb.Fatalf("write tar header %q: %v", hdr.Name, err)
		}
		if _, err := tw.Write([]byte(entry.body)); err != nil {
			tb.Fatalf("write tar body %q: %v", hdr.Name, err)
		}
	}
	if err := tw.Close(); err != nil {
		tb.Fatalf("close tar: %v", err)
	}
	return buf.Bytes()
}

func gzipped(tb testing.TB, data []byte) []byte {
	tb.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		tb.Fatalf("gzip: %v", err)
	}
	if err := zw.Close(); err != nil {
		tb.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func readString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func TestHandleFileArchiveWritesFiles(t *testing.T) {
	for _, compress := range []bool{false, true} {
		t.Run(fmt.Sprintf("gzip=%v", compress), func(t *testing.T) {
			target := filepath.Join(tempBaseDir(t), "new", "target")
			if err := os.MkdirAll(target, 0o755); err != nil {
				t.Fatalf("mkdir target: %v", err)
			}
			if err := os.WriteFile(filepath.Join(target, "x.txt"), []byte("old content"), 0o600); err != nil {
				t.Fatalf("write existing file: %v", err)
			}
			// What the daemon's 0755 turns into under this process's umask.
			reference := filepath.Join(t.TempDir(), "reference")
			if err := os.Mkdir(reference, 0o755); err != nil {
				t.Fatalf("mkdir reference: %v", err)
			}
			refInfo, err := os.Stat(reference)
			if err != nil {
				t.Fatalf("stat reference: %v", err)
			}

			setuid := tarFile("deep/nested/y.txt", "yy")
			setuid.hdr.Mode = 0o4755
			// "./" and "./"-prefixed names are what `tar -C dir .` writes.
			body := buildTar(t,
				tarEntry{hdr: tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755}},
				tarEntry{hdr: tar.Header{Name: "./empty/", Typeflag: tar.TypeDir, Mode: 0o700}},
				tarFile("./x.txt", "new"),
				setuid,
			)
			if compress {
				body = gzipped(t, body)
			}

			res, err := HandleFileArchive(target, bytes.NewReader(body))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res != (ArchiveResult{Files: 2, Bytes: 5}) {
				t.Fatalf("unexpected result: %+v", res)
			}
			if got := readString(t, filepath.Join(target, "x.txt")); got != "new" {
				t.Fatalf("existing file not overwritten: %q", got)
			}
			fi, err := os.Stat(filepath.Join(target, "x.txt"))
			if err != nil {
				t.Fatalf("stat existing file: %v", err)
			}
			if fi.Mode().Perm() != 0o600 {
				t.Fatalf("existing file should keep its mode 0600, got %v", fi.Mode().Perm())
			}
			if got := readString(t, filepath.Join(target, "deep", "nested", "y.txt")); got != "yy" {
				t.Fatalf("nested file: %q", got)
			}
			fi, err = os.Stat(filepath.Join(target, "deep", "nested", "y.txt"))
			if err != nil {
				t.Fatalf("stat nested file: %v", err)
			}
			if fi.Mode()&(os.ModeSetuid|0o111) != 0 {
				t.Fatalf("archive mode was applied: %v", fi.Mode())
			}
			fi, err = os.Stat(filepath.Join(target, "empty"))
			if err != nil || !fi.IsDir() {
				t.Fatalf("empty directory not created: %v", err)
			}
			if fi.Mode().Perm() != refInfo.Mode().Perm() {
				t.Fatalf("archive directory mode was applied: got %v, want %v", fi.Mode().Perm(), refInfo.Mode().Perm())
			}
		})
	}
}

func TestHandleFileArchiveCreatesTargetDirectory(t *testing.T) {
	target := filepath.Join(tempBaseDir(t), "a", "b")

	if _, err := HandleFileArchive(target, bytes.NewReader(buildTar(t, tarFile("f.txt", "f")))); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := readString(t, filepath.Join(target, "f.txt")); got != "f" {
		t.Fatalf("file: %q", got)
	}
}

func TestHandleFileArchiveKeepsEntriesBeforeFailure(t *testing.T) {
	target := tempBaseDir(t)
	body := buildTar(t,
		tarFile("first.txt", "1"),
		tarEntry{hdr: tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "first.txt"}},
		tarFile("after.txt", "2"),
	)

	if _, err := HandleFileArchive(target, bytes.NewReader(body)); err == nil {
		t.Fatal("expected the symlink to be refused")
	}
	if got := readString(t, filepath.Join(target, "first.txt")); got != "1" {
		t.Fatalf("entry before the failure: %q", got)
	}
	if _, err := os.Lstat(filepath.Join(target, "after.txt")); !os.IsNotExist(err) {
		t.Fatalf("entry after the failure was written, stat err: %v", err)
	}
}

func TestHandleFileArchiveRefusals(t *testing.T) {
	truncated := buildTar(t, tarFile("big.txt", strings.Repeat("x", 100)))[:512+10]

	tests := []struct {
		name string
		// body builds the archive; base is the parent of the target directory,
		// where nothing may be written.
		body func(t *testing.T, base string) []byte
		// setup prepares the target directory before the unpack.
		setup func(t *testing.T, base, target string)
	}{
		{
			name: "absolute path",
			body: func(t *testing.T, base string) []byte {
				return buildTar(t, tarFile(filepath.Join(base, "outside.txt"), "x"))
			},
		},
		{
			name: "parent directory",
			body: func(t *testing.T, _ string) []byte { return buildTar(t, tarFile("../outside.txt", "x")) },
		},
		{
			name: "parent directory that stays inside",
			body: func(t *testing.T, _ string) []byte { return buildTar(t, tarFile("a/../outside.txt", "x")) },
		},
		{
			name: "symlink",
			body: func(t *testing.T, base string) []byte {
				return buildTar(t, tarEntry{hdr: tar.Header{Name: "outside.txt", Typeflag: tar.TypeSymlink, Linkname: base}})
			},
		},
		{
			name: "hard link",
			body: func(t *testing.T, _ string) []byte {
				return buildTar(t, tarFile("a.txt", "a"), tarEntry{hdr: tar.Header{Name: "outside.txt", Typeflag: tar.TypeLink, Linkname: "a.txt"}})
			},
		},
		{
			name: "character device",
			body: func(t *testing.T, _ string) []byte {
				return buildTar(t, tarEntry{hdr: tar.Header{Name: "outside.txt", Typeflag: tar.TypeChar, Devmajor: 1, Devminor: 3}})
			},
		},
		{
			name: "block device",
			body: func(t *testing.T, _ string) []byte {
				return buildTar(t, tarEntry{hdr: tar.Header{Name: "outside.txt", Typeflag: tar.TypeBlock, Devmajor: 8}})
			},
		},
		{
			name: "fifo",
			body: func(t *testing.T, _ string) []byte {
				return buildTar(t, tarEntry{hdr: tar.Header{Name: "outside.txt", Typeflag: tar.TypeFifo}})
			},
		},
		{
			name: "existing symlink out of the target",
			setup: func(t *testing.T, base, target string) {
				if err := os.Symlink(base, filepath.Join(target, "link")); err != nil {
					t.Fatalf("symlink: %v", err)
				}
			},
			body: func(t *testing.T, _ string) []byte { return buildTar(t, tarFile("link/outside.txt", "x")) },
		},
		{
			name: "invalid tar header",
			body: func(t *testing.T, _ string) []byte { return bytes.Repeat([]byte("x"), 512) },
		},
		{
			name: "truncated file content",
			body: func(t *testing.T, _ string) []byte { return truncated },
		},
		{
			name: "invalid gzip",
			body: func(t *testing.T, _ string) []byte {
				return append([]byte{0x1f, 0x8b}, bytes.Repeat([]byte("x"), 20)...)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			base := tempBaseDir(t)
			target := filepath.Join(base, "target")
			if err := os.MkdirAll(target, 0o755); err != nil {
				t.Fatalf("mkdir target: %v", err)
			}
			if tc.setup != nil {
				tc.setup(t, base, target)
			}

			_, err := HandleFileArchive(target, bytes.NewReader(tc.body(t, base)))
			if err == nil {
				t.Fatal("expected the archive to be refused")
			}
			if code := fileOpStatusCode(err); code != http.StatusBadRequest {
				t.Fatalf("expected %d, got %d: %v", http.StatusBadRequest, code, err)
			}
			if _, statErr := os.Lstat(filepath.Join(base, "outside.txt")); !os.IsNotExist(statErr) {
				t.Fatalf("an entry landed outside the target, stat err: %v", statErr)
			}
			if _, statErr := os.Lstat(filepath.Join(target, "outside.txt")); !os.IsNotExist(statErr) {
				t.Fatalf("a refused entry was written, stat err: %v", statErr)
			}
		})
	}
}

// The tar ends before the gzip stream does, so a broken gzip footer only shows
// when the stream is read to its end.
func TestHandleFileArchiveChecksGzipFooter(t *testing.T) {
	valid := gzipped(t, buildTar(t, tarFile("a.txt", "a")))
	badChecksum := bytes.Clone(valid)
	badChecksum[len(badChecksum)-8] ^= 0xff

	for name, body := range map[string][]byte{
		"bad checksum":   badChecksum,
		"missing footer": valid[:len(valid)-8],
	} {
		t.Run(name, func(t *testing.T) {
			_, err := HandleFileArchive(tempBaseDir(t), bytes.NewReader(body))
			if err == nil {
				t.Fatal("expected the broken gzip stream to be refused")
			}
			if code := fileOpStatusCode(err); code != http.StatusBadRequest {
				t.Fatalf("expected %d, got %d: %v", http.StatusBadRequest, code, err)
			}
		})
	}
}

// A pax sparse file reaches the caller as a regular file, so the type check
// alone would let a tiny body write gigabytes of zeros.
func TestHandleFileArchiveRefusesSparseFiles(t *testing.T) {
	target := tempBaseDir(t)

	_, err := HandleFileArchive(target, bytes.NewReader(sparseTar(t, "sparse.bin", 1<<30))) // 1 GiB
	if err == nil || !strings.Contains(err.Error(), "sparse files are not allowed") {
		t.Fatalf("expected the sparse file to be refused, got %v", err)
	}
	if code := fileOpStatusCode(err); code != http.StatusBadRequest {
		t.Fatalf("expected %d, got %d", http.StatusBadRequest, code)
	}
	if _, statErr := os.Lstat(filepath.Join(target, "sparse.bin")); !os.IsNotExist(statErr) {
		t.Fatalf("sparse file was written, stat err: %v", statErr)
	}
}

func FuzzHandleFileArchive(fuzz *testing.F) {
	fuzz.Add(buildTar(fuzz, tarFile("./x.txt", "new"), tarFile("deep/nested/y.txt", "yy")))
	fuzz.Add(gzipped(fuzz, buildTar(fuzz, tarFile("a.txt", "a"))))
	fuzz.Add(buildTar(fuzz, tarFile("../outside.txt", "x")))
	fuzz.Fuzz(func(t *testing.T, body []byte) {
		base := tempBaseDir(t)
		_, _ = HandleFileArchive(filepath.Join(base, "target"), bytes.NewReader(body))

		entries, err := os.ReadDir(base)
		if err != nil {
			t.Fatalf("read %s: %v", base, err)
		}
		if len(entries) != 1 || entries[0].Name() != "target" {
			t.Fatalf("the archive left %v next to the target directory", entries)
		}
	})
}

// sparseTar builds a pax sparse file (format 1.0) of realSize bytes, all hole,
// by hand, since tar.Writer does not write sparse files: a pax header written
// as a regular entry with its type patched afterwards, then the entry whose
// data starts with an empty sparse map.
func sparseTar(t *testing.T, name string, realSize int64) []byte {
	t.Helper()
	record := func(key, value string) string {
		rest := " " + key + "=" + value + "\n"
		recordLength := len(rest) + len(strconv.Itoa(len(rest)))
		if len(strconv.Itoa(recordLength)) > len(strconv.Itoa(len(rest))) {
			recordLength = len(rest) + len(strconv.Itoa(recordLength))
		}
		return strconv.Itoa(recordLength) + rest
	}
	pax := record("GNU.sparse.major", "1") + record("GNU.sparse.minor", "0") +
		record("GNU.sparse.name", name) + record("GNU.sparse.realsize", strconv.FormatInt(realSize, 10))
	sparseMap := make([]byte, 512)
	copy(sparseMap, "0\n")

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, entry := range []struct {
		name string
		data []byte
	}{{"PaxHeaders/" + name, []byte(pax)}, {"GNUSparseFile/" + name, sparseMap}} {
		hdr := &tar.Header{Name: entry.name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(entry.data)), Format: tar.FormatUSTAR}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write header: %v", err)
		}
		if _, err := tw.Write(entry.data); err != nil {
			t.Fatalf("write data: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}

	data := buf.Bytes()
	header := data[:512]
	header[156] = tar.TypeXHeader
	copy(header[148:156], "        ")
	var sum int64
	for _, headerByte := range header {
		sum += int64(headerByte)
	}
	copy(header[148:156], fmt.Sprintf("%06o\x00 ", sum))
	return data
}

func TestFileOpStatusCode(t *testing.T) {
	base := tempBaseDir(t)
	dir := filepath.Join(base, "dir")
	file := filepath.Join(dir, "file.txt")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := os.Symlink(base, filepath.Join(dir, "link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	_, invalidArchive := HandleFileArchive(base, strings.NewReader("not a tar"))
	_, pathEscapes := HandleFileArchive(dir, bytes.NewReader(buildTar(t, tarFile("link/a.txt", "x"))))
	const recursive = false
	const overwrite = true
	_, notDirectory := HandleFileList(file, FileListOptions{Recursive: recursive})
	_, notFound := HandleFileStat(filepath.Join(base, "missing"))
	_, invalidArgument := HandleFileStat("a\x00b")
	_, notFoundUnderAlreadyExists := HandleFileStat(filepath.Join(base, "already exists", "missing"))
	// Built by hand: a real permission error needs a user other than root.
	denied := filepath.Join(base, "not found")
	permission := fmt.Errorf("file_list readdir %s: %w", denied,
		&fs.PathError{Op: "open", Path: denied, Err: syscall.EACCES})

	tests := []struct {
		name string
		err  error
		want int
	}{
		{"invalid archive", invalidArchive, http.StatusBadRequest},
		{"path escapes from parent", pathEscapes, http.StatusBadRequest},
		{"write: file already exists", HandleFileWrite(file, nil, 0, FileWriteOptions{}), http.StatusConflict},
		{"copy: destination already exists", HandleFileCopy(file, file, FileCopyOptions{}), http.StatusConflict},
		{"move: destination already exists", HandleFileMove(file, file, FileMoveOptions{}), http.StatusConflict},
		{"not found", notFound, http.StatusNotFound},
		{"copy: source is a directory", HandleFileCopy(dir, filepath.Join(base, "copy"), FileCopyOptions{}), http.StatusBadRequest},
		{"copy: destination inside source", HandleFileCopy(dir, filepath.Join(dir, "child"), FileCopyOptions{Recursive: true}), http.StatusBadRequest},
		{"move: destination inside source", HandleFileMove(dir, filepath.Join(dir, "child"), FileMoveOptions{}), http.StatusBadRequest},
		{"invalid argument", invalidArgument, http.StatusBadRequest},
		{"directory not empty", HandleFileDelete(dir, FileDeleteOptions{}), http.StatusBadRequest},
		{"write: target is a directory", HandleFileWrite(dir, nil, 0, FileWriteOptions{Overwrite: overwrite}), http.StatusBadRequest},
		{"list: target is a file", notDirectory, http.StatusBadRequest},
		{"mkdir of an existing directory", HandleFileMkdir(dir, FileMkdirOptions{}), http.StatusInternalServerError},
		{"permission error under a path containing not found", permission, http.StatusInternalServerError},
		{"not found under a path containing already exists", notFoundUnderAlreadyExists, http.StatusNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.err == nil {
				t.Fatal("expected an error")
			}
			if code := fileOpStatusCode(tc.err); code != tc.want {
				t.Fatalf("expected %d, got %d: %v", tc.want, code, tc.err)
			}
		})
	}
}

func TestHandleFileListResolvesSymlinks(t *testing.T) {
	base := tempBaseDir(t)
	targetDirectory := filepath.Join(base, "volume")
	if err := os.MkdirAll(filepath.Join(targetDirectory, "nested"), 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	targetBody := "target-file-content-longer-than-link"
	targetFile := filepath.Join(targetDirectory, "nested", "guide.md")
	if err := os.WriteFile(targetFile, []byte(targetBody), 0o644); err != nil {
		t.Fatalf("write target file: %v", err)
	}

	workspaceDirectory := filepath.Join(base, "workspace")
	if err := os.MkdirAll(workspaceDirectory, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	directoryLink := filepath.Join(workspaceDirectory, "knowledge-base")
	targetsByLinkPath := map[string]string{
		directoryLink: targetDirectory,
		filepath.Join(workspaceDirectory, "doc.md"):    targetFile,
		filepath.Join(workspaceDirectory, "broken"):    filepath.Join(base, "missing"),
		filepath.Join(workspaceDirectory, "broken.md"): filepath.Join(base, "missing"),
		filepath.Join(workspaceDirectory, "loop"):      filepath.Join(workspaceDirectory, "loop"),
		filepath.Join(workspaceDirectory, "up"):        workspaceDirectory,
	}
	for linkPath, target := range targetsByLinkPath {
		if err := os.Symlink(target, linkPath); err != nil {
			t.Fatalf("symlink %s -> %s: %v", linkPath, target, err)
		}
	}

	entries, err := HandleFileList(workspaceDirectory, FileListOptions{})
	if err != nil {
		t.Fatalf("non-recursive list: %v", err)
	}
	entriesByName := make(map[string]FileInfo, len(entries))
	for _, entry := range entries {
		entriesByName[entry.Name] = entry
	}
	if directoryEntry := entriesByName["knowledge-base"]; !directoryEntry.IsDir || directoryEntry.Type != "directory" {
		t.Fatalf("knowledge-base = %+v, want directory", directoryEntry)
	}
	if fileEntry := entriesByName["doc.md"]; fileEntry.IsDir || fileEntry.Type != "file" || fileEntry.Size != int64(len(targetBody)) {
		t.Fatalf("doc.md = %+v, want file with size %d", fileEntry, len(targetBody))
	}
	if brokenEntry := entriesByName["broken"]; brokenEntry.Name == "" || brokenEntry.IsDir || brokenEntry.Type != "file" {
		t.Fatalf("broken = %+v, want fallback file entry", brokenEntry)
	}
	if loopEntry := entriesByName["loop"]; loopEntry.Name == "" || loopEntry.IsDir || loopEntry.Type != "file" {
		t.Fatalf("loop = %+v, want fallback file entry", loopEntry)
	}

	// Extension filtering keeps symlinked directories just like real directories.
	filtered, err := HandleFileList(workspaceDirectory, FileListOptions{Extension: ".md"})
	if err != nil {
		t.Fatalf("filtered list: %v", err)
	}
	filteredByName := make(map[string]FileInfo, len(filtered))
	for _, entry := range filtered {
		filteredByName[entry.Name] = entry
	}
	if !filteredByName["knowledge-base"].IsDir {
		t.Fatalf("filtered list dropped symlinked directory: %+v", filtered)
	}
	if filteredByName["doc.md"].Name == "" {
		t.Fatalf("filtered list dropped matching symlinked file: %+v", filtered)
	}
	if filteredByName["broken"].Name != "" {
		t.Fatalf("filtered list kept non-matching broken symlink: %+v", filtered)
	}
	if filteredByName["broken.md"].Name != "" {
		t.Fatalf("filtered list kept matching broken symlink: %+v", filtered)
	}

	// Recursive list skips descending into nested symlinked directories (up -> workspace),
	// avoiding cycles while still reporting their target type.
	recursiveEntries, err := HandleFileList(workspaceDirectory, FileListOptions{Recursive: true})
	if err != nil {
		t.Fatalf("recursive list: %v", err)
	}
	recursiveByName := make(map[string]FileInfo, len(recursiveEntries))
	for _, entry := range recursiveEntries {
		recursiveByName[entry.Name] = entry
	}
	if !recursiveByName["knowledge-base"].IsDir || !recursiveByName["up"].IsDir {
		t.Fatalf("recursive list did not resolve symlinked directories: %+v", recursiveEntries)
	}
	if recursiveByName["knowledge-base/nested"].Name != "" {
		t.Fatalf("recursive list descended into nested symlinked directory: %+v", recursiveEntries)
	}

	// Recursive list rooted at a symlinked directory walks its children.
	walkedLink, err := HandleFileList(directoryLink, FileListOptions{Recursive: true, Extension: ".md"})
	if err != nil {
		t.Fatalf("recursive list on symlinked root: %v", err)
	}
	walkedByName := make(map[string]FileInfo, len(walkedLink))
	for _, entry := range walkedLink {
		walkedByName[entry.Name] = entry
	}
	if !walkedByName["nested"].IsDir || walkedByName[filepath.Join("nested", "guide.md")].Size != int64(len(targetBody)) {
		t.Fatalf("walked symlinked root = %+v, want nested/ and nested/guide.md", walkedLink)
	}

	// Recursive filtering drops a matching broken symlink too.
	recursiveFiltered, err := HandleFileList(workspaceDirectory, FileListOptions{Recursive: true, Extension: ".md"})
	if err != nil {
		t.Fatalf("recursive filtered list: %v", err)
	}
	for _, entry := range recursiveFiltered {
		if entry.Name == "broken.md" {
			t.Fatalf("recursive filtered list kept matching broken symlink: %+v", recursiveFiltered)
		}
	}
}

// Each flag of the file endpoints is tested with both of its values, through
// the HTTP handler that reads it.
func TestFileEndpointsHonorTheirFlags(t *testing.T) {
	handler := NewHandler(DefaultExecConfig())
	for _, tc := range []struct {
		name       string
		files      []string // "name=content" is a file, "name/" a directory, under the base
		method     string
		target     string // {base} is the base directory
		body       string
		want       int
		wantExists []string
		wantGone   []string
	}{
		{name: "write without overwrite keeps the file", files: []string{"f=old"}, method: http.MethodPut, target: "/files?path={base}/f&overwrite=false", body: "new", want: http.StatusConflict, wantExists: []string{"f=old"}},
		{name: "write overwrites by default", files: []string{"f=old"}, method: http.MethodPut, target: "/files?path={base}/f", body: "new", want: http.StatusOK, wantExists: []string{"f=new"}},
		{name: "write overwrites when asked", files: []string{"f=old"}, method: http.MethodPut, target: "/files?path={base}/f&overwrite=true", body: "new", want: http.StatusOK, wantExists: []string{"f=new"}},
		{name: "delete of a directory without recursive", files: []string{"d/", "d/a=x"}, method: http.MethodDelete, target: "/files?path={base}/d", want: http.StatusBadRequest, wantExists: []string{"d/a=x"}},
		{name: "delete of a directory with recursive", files: []string{"d/", "d/a=x"}, method: http.MethodDelete, target: "/files?path={base}/d&recursive=true", want: http.StatusNoContent, wantGone: []string{"d"}},
		{name: "delete of a missing path without force", method: http.MethodDelete, target: "/files?path={base}/missing", want: http.StatusNotFound},
		{name: "delete of a missing path with force", method: http.MethodDelete, target: "/files?path={base}/missing&force=true", want: http.StatusNoContent},
		{name: "copy onto a file without overwrite", files: []string{"a=1", "b=2"}, method: http.MethodPost, target: "/files/copy", body: `{"src":"{base}/a","dest":"{base}/b"}`, want: http.StatusConflict, wantExists: []string{"b=2"}},
		{name: "copy onto a file with overwrite", files: []string{"a=1", "b=2"}, method: http.MethodPost, target: "/files/copy", body: `{"src":"{base}/a","dest":"{base}/b","overwrite":true}`, want: http.StatusOK, wantExists: []string{"b=1"}},
		{name: "copy of a directory without recursive", files: []string{"d/", "d/a=1"}, method: http.MethodPost, target: "/files/copy", body: `{"src":"{base}/d","dest":"{base}/e"}`, want: http.StatusBadRequest, wantGone: []string{"e"}},
		{name: "copy of a directory with recursive", files: []string{"d/", "d/a=1"}, method: http.MethodPost, target: "/files/copy", body: `{"src":"{base}/d","dest":"{base}/e","recursive":true}`, want: http.StatusOK, wantExists: []string{"e/a=1"}},
		{name: "move onto a file without overwrite", files: []string{"a=1", "b=2"}, method: http.MethodPost, target: "/files/move", body: `{"src":"{base}/a","dest":"{base}/b"}`, want: http.StatusConflict, wantExists: []string{"a=1", "b=2"}},
		{name: "move onto a file with overwrite", files: []string{"a=1", "b=2"}, method: http.MethodPost, target: "/files/move", body: `{"src":"{base}/a","dest":"{base}/b","overwrite":true}`, want: http.StatusOK, wantExists: []string{"b=1"}, wantGone: []string{"a"}},
		{name: "mkdir below a missing directory without recursive", method: http.MethodPost, target: "/mkdir?path={base}/x/y", want: http.StatusNotFound, wantGone: []string{"x"}},
		{name: "mkdir below a missing directory with recursive", method: http.MethodPost, target: "/mkdir?path={base}/x/y&recursive=true", want: http.StatusCreated, wantExists: []string{"x/y/"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := tempBaseDir(t)
			for _, entry := range tc.files {
				name, content, isFile := strings.Cut(entry, "=")
				var err error
				if isFile {
					err = os.WriteFile(filepath.Join(base, name), []byte(content), 0o644)
				} else {
					err = os.Mkdir(filepath.Join(base, name), 0o755)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			request := httptest.NewRequest(tc.method, strings.ReplaceAll(tc.target, "{base}", base), strings.NewReader(strings.ReplaceAll(tc.body, "{base}", base)))
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			if recorder.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", recorder.Code, tc.want, recorder.Body.String())
			}
			for _, entry := range tc.wantExists {
				name, content, isFile := strings.Cut(entry, "=")
				data, err := os.ReadFile(filepath.Join(base, name))
				if strings.HasSuffix(name, "/") {
					_, err = os.Stat(filepath.Join(base, name))
				} else if isFile && string(data) != content {
					t.Errorf("%s = %q, want %q", name, data, content)
				}
				if err != nil {
					t.Errorf("%s: %v", name, err)
				}
			}
			for _, name := range tc.wantGone {
				if _, err := os.Lstat(filepath.Join(base, name)); !os.IsNotExist(err) {
					t.Errorf("%s still exists", name)
				}
			}
		})
	}
}

func tempBaseDir(t *testing.T) string {
	t.Helper()
	base, err := os.MkdirTemp("", "daemon-files-test-")
	if err != nil {
		t.Fatalf("mktemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })

	// Resolve symlinks so the test path is stable on macOS (/var vs /private/var).
	resolvedBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("eval symlinks: %v", err)
	}
	return resolvedBase
}
