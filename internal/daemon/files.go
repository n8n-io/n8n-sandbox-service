// Implement the file operations of the daemon: list, write, append, delete,
// copy, move, mkdir, archive and stat.

package daemon

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/n8n-io/sandbox-service/internal/safetar"
)

var errFileTooLarge = errors.New("file_write: data exceeds limit")

// fileOpError is an error of the daemon's own that carries its HTTP status.
type fileOpError struct {
	status int
	msg    string
}

func (e *fileOpError) Error() string { return e.msg }

// resolvePath resolves path from the sandbox filesystem root.
func resolvePath(path string) string {
	return filepath.Join("/", filepath.Clean("/"+path))
}

// fileListEntryInfo resolves symlink targets so HandleFileList matches
// HandleFileStat. Broken or unreadable links fall back to link metadata.
func fileListEntryInfo(entryPath string, entry os.DirEntry) (os.FileInfo, error) {
	if entry.Type()&os.ModeSymlink != 0 {
		if targetInfo, err := os.Stat(entryPath); err == nil {
			return targetInfo, nil
		}
	}
	return entry.Info()
}

// matchesExtensionFilter reports whether an entry passes the extension filter.
// Directories always pass. An entry that still has ModeSymlink is a link that
// fileListEntryInfo could not resolve, so it never passes.
func matchesExtensionFilter(name string, entryInfo os.FileInfo, extension string) bool {
	if extension == "" || entryInfo.IsDir() {
		return true
	}
	return entryInfo.Mode()&os.ModeSymlink == 0 && strings.HasSuffix(name, extension)
}

// FileListOptions are the settings of HandleFileList.
type FileListOptions struct {
	Recursive bool
	Extension string
}

// HandleFileList returns directory entries for the directory at path.
// If options.Recursive is true, it walks the tree. If options.Extension is
// non-empty, only files matching that extension are returned.
func HandleFileList(path string, options FileListOptions) ([]FileInfo, error) {
	resolved := resolvePath(path)

	if !options.Recursive {
		entries, err := os.ReadDir(resolved)
		if err != nil {
			return nil, fmt.Errorf("file_list readdir %s: %w", resolved, err)
		}

		infos := make([]FileInfo, 0, len(entries))
		for _, entry := range entries {
			entryInfo, err := fileListEntryInfo(filepath.Join(resolved, entry.Name()), entry)
			if err != nil {
				continue
			}
			if !matchesExtensionFilter(entry.Name(), entryInfo, options.Extension) {
				continue
			}
			infos = append(infos, fileInfoFrom(entry.Name(), entryInfo))
		}
		return infos, nil
	}

	// Follow a symlinked root directory so WalkDir enters it; WalkDir still
	// skips descending into nested symlinked directories, avoiding cycles.
	walkRoot := resolved
	if targetRoot, err := filepath.EvalSymlinks(resolved); err == nil {
		walkRoot = targetRoot
	}

	var infos []FileInfo
	err := filepath.WalkDir(walkRoot, func(walkPath string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil // skip entries we cannot access
		}
		if walkPath == walkRoot {
			return nil
		}
		entryInfo, err := fileListEntryInfo(walkPath, entry)
		if err != nil {
			return nil
		}
		if !matchesExtensionFilter(entry.Name(), entryInfo, options.Extension) {
			return nil
		}
		relativePath, _ := filepath.Rel(walkRoot, walkPath)
		infos = append(infos, fileInfoFrom(relativePath, entryInfo))
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("file_list walk %s: %w", resolved, err)
	}
	if infos == nil {
		infos = []FileInfo{}
	}
	return infos, nil
}

// FileWriteOptions are the settings of HandleFileWrite.
type FileWriteOptions struct {
	Overwrite bool
}

// HandleFileWrite writes data to path, creating intermediate
// directories as needed. If maxBytes is > 0, the write is rejected when
// len(data) exceeds maxBytes. If options.Overwrite is false and the file
// already exists, an error is returned.
func HandleFileWrite(path string, data []byte, maxBytes int64, options FileWriteOptions) error {
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return fmt.Errorf("%w: size %d, limit %d", errFileTooLarge, len(data), maxBytes)
	}

	resolved := resolvePath(path)

	// Ensure parent directory exists.
	dir := filepath.Dir(resolved)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // The daemon runs as the sandbox user and the client chooses the path; 0o755 is the usual mode of a directory.
		return fmt.Errorf("file_write mkdir %s: %w", dir, err)
	}

	if options.Overwrite {
		if err := os.WriteFile(resolved, data, 0o644); err != nil { //nolint:gosec // The daemon runs as the sandbox user and the client chooses the path; the other write paths use 0o644 too.
			return fmt.Errorf("file_write write %s: %w", resolved, err)
		}
		return nil
	}

	// Atomic create-only write when overwrite is disabled.
	file, err := os.OpenFile(resolved, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // The daemon runs as the sandbox user and the client chooses the path; 0o644 matches the overwrite branch.
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return &fileOpError{http.StatusConflict, fmt.Sprintf("file_write: file already exists: %s", path)}
		}
		return fmt.Errorf("file_write open %s: %w", resolved, err)
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return fmt.Errorf("file_write write %s: %w", resolved, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("file_write close %s: %w", resolved, err)
	}
	return nil
}

// HandleFileAppend appends data to the file at path, creating the
// file and intermediate directories if they don't exist.
func HandleFileAppend(path string, data []byte) error {
	resolved := resolvePath(path)

	dir := filepath.Dir(resolved)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // The daemon runs as the sandbox user and the client chooses the path; 0o755 is the usual mode of a directory.
		return fmt.Errorf("file_append mkdir %s: %w", dir, err)
	}

	file, err := os.OpenFile(resolved, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644) //nolint:gosec // The daemon runs as the sandbox user and the client chooses the path; 0o644 matches HandleFileWrite.
	if err != nil {
		return fmt.Errorf("file_append open %s: %w", resolved, err)
	}
	defer file.Close()

	if _, err := file.Write(data); err != nil {
		return fmt.Errorf("file_append write %s: %w", resolved, err)
	}
	return nil
}

// FileDeleteOptions are the settings of HandleFileDelete.
type FileDeleteOptions struct {
	Recursive bool
	Force     bool
}

// HandleFileDelete removes the file or directory at path.
// If options.Recursive is true, it removes non-empty directories. If
// options.Force is true, "not found" errors are ignored.
func HandleFileDelete(path string, options FileDeleteOptions) error {
	resolved := resolvePath(path)

	var removeErr error
	if options.Recursive {
		removeErr = os.RemoveAll(resolved)
	} else {
		removeErr = os.Remove(resolved)
	}

	if removeErr != nil {
		if options.Force && os.IsNotExist(removeErr) {
			return nil
		}
		return fmt.Errorf("file_delete remove %s: %w", resolved, removeErr)
	}
	return nil
}

// FileCopyOptions are the settings of HandleFileCopy.
type FileCopyOptions struct {
	Recursive bool
	Overwrite bool
}

// HandleFileCopy copies a file or directory from srcPath to destPath.
// If options.Recursive is true, directories are copied recursively. If
// options.Overwrite is false and the destination exists, an error is returned.
func HandleFileCopy(srcPath, destPath string, options FileCopyOptions) error {
	resolvedSrc := resolvePath(srcPath)
	resolvedDest := resolvePath(destPath)

	srcInfo, err := os.Stat(resolvedSrc)
	if err != nil {
		return fmt.Errorf("file_copy stat src %s: %w", resolvedSrc, err)
	}

	if !options.Overwrite {
		if _, err := os.Stat(resolvedDest); err == nil {
			return &fileOpError{http.StatusConflict, fmt.Sprintf("file_copy: destination already exists: %s", destPath)}
		}
	}

	if srcInfo.IsDir() {
		if !options.Recursive {
			return &fileOpError{http.StatusBadRequest, "file_copy: source is a directory, use recursive option"}
		}
		if isSameOrSubpath(resolvedSrc, resolvedDest) {
			return &fileOpError{http.StatusBadRequest, "file_copy: destination must not be inside source directory"}
		}
		return copyDir(resolvedSrc, resolvedDest)
	}

	return copyFile(resolvedSrc, resolvedDest)
}

// FileMoveOptions are the settings of HandleFileMove.
type FileMoveOptions struct {
	Overwrite bool
}

// HandleFileMove moves a file or directory from srcPath to destPath.
// If options.Overwrite is false and the destination exists, an error is
// returned.
func HandleFileMove(srcPath, destPath string, options FileMoveOptions) error {
	resolvedSrc := resolvePath(srcPath)
	resolvedDest := resolvePath(destPath)

	if !options.Overwrite {
		if _, err := os.Stat(resolvedDest); err == nil {
			return &fileOpError{http.StatusConflict, fmt.Sprintf("file_move: destination already exists: %s", destPath)}
		}
	}

	srcInfo, err := os.Stat(resolvedSrc)
	if err != nil {
		return fmt.Errorf("file_move stat src %s: %w", resolvedSrc, err)
	}
	if srcInfo.IsDir() && isSameOrSubpath(resolvedSrc, resolvedDest) {
		return &fileOpError{http.StatusBadRequest, "file_move: destination must not be inside source directory"}
	}

	// Ensure parent directory of destination exists.
	if err := os.MkdirAll(filepath.Dir(resolvedDest), 0o755); err != nil { //nolint:gosec // The daemon runs as the sandbox user and the client chooses the path; 0o755 is the usual mode of a directory.
		return fmt.Errorf("file_move mkdir dest: %w", err)
	}

	if err := os.Rename(resolvedSrc, resolvedDest); err != nil {
		var linkErr *os.LinkError
		if !errors.As(err, &linkErr) || !errors.Is(linkErr.Err, syscall.EXDEV) {
			return fmt.Errorf("file_move rename %s -> %s: %w", resolvedSrc, resolvedDest, err)
		}

		// Cross-device move: fall back to copy + delete.
		if srcInfo.IsDir() {
			if cpErr := copyDir(resolvedSrc, resolvedDest); cpErr != nil {
				return fmt.Errorf("file_move copy fallback: %w", cpErr)
			}
		} else {
			if cpErr := copyFile(resolvedSrc, resolvedDest); cpErr != nil {
				return fmt.Errorf("file_move copy fallback: %w", cpErr)
			}
		}
		if rmErr := os.RemoveAll(resolvedSrc); rmErr != nil {
			return fmt.Errorf("file_move remove src after copy: %w", rmErr)
		}
	}
	return nil
}

// FileMkdirOptions are the settings of HandleFileMkdir.
type FileMkdirOptions struct {
	Recursive bool
}

// HandleFileMkdir creates a directory at path. If options.Recursive is true,
// intermediate directories are created as needed.
func HandleFileMkdir(path string, options FileMkdirOptions) error {
	resolved := resolvePath(path)

	if options.Recursive {
		if err := os.MkdirAll(resolved, 0o755); err != nil { //nolint:gosec // The daemon runs as the sandbox user and the client chooses the path; 0o755 is the usual mode of a directory.
			return fmt.Errorf("file_mkdir mkdirall %s: %w", resolved, err)
		}
	} else {
		if err := os.Mkdir(resolved, 0o755); err != nil { //nolint:gosec // The daemon runs as the sandbox user and the client chooses the path; 0o755 is the usual mode of a directory.
			return fmt.Errorf("file_mkdir mkdir %s: %w", resolved, err)
		}
	}
	return nil
}

// HandleFileArchive unpacks a tar archive, plain or gzip-compressed, into the
// directory at path, creating it and any missing parent directories, and
// overwrites existing files. Only regular files and directories are accepted.
// Entries are written in order: the first failure stops the unpack and leaves
// the entries before it in place. Every write goes through an os.Root on the
// target directory, so no entry lands outside it, not even through a symlink
// that is already there.
func HandleFileArchive(path string, body io.Reader) (ArchiveResult, error) {
	resolved := resolvePath(path)

	if err := os.MkdirAll(resolved, 0o755); err != nil { //nolint:gosec // The daemon runs as the sandbox user and the client chooses the path; 0o755 is the usual mode of a directory.
		return ArchiveResult{}, fmt.Errorf("file_archive mkdir %s: %w", resolved, err)
	}
	root, err := os.OpenRoot(resolved)
	if err != nil {
		return ArchiveResult{}, fmt.Errorf("file_archive open %s: %w", resolved, err)
	}
	defer root.Close()

	stats, err := safetar.Extract(body, root, safetar.Policy{})
	res := ArchiveResult{Files: stats.Files, Bytes: stats.Bytes}
	if err != nil {
		var entryErr *safetar.EntryError
		if errors.As(err, &entryErr) {
			return res, fmt.Errorf("file_archive entry %q: %w", entryErr.Name, entryErr.Err)
		}
		return res, fmt.Errorf("file_archive: %w", err)
	}
	return res, nil
}

// HandleFileStat returns metadata about the file or directory at path.
func HandleFileStat(path string) (*FileStatInfo, error) {
	resolved := resolvePath(path)

	fi, err := os.Stat(resolved)
	if err != nil {
		return nil, fmt.Errorf("file_stat stat %s: %w", resolved, err)
	}

	fileType := "file"
	if fi.IsDir() {
		fileType = "directory"
	}

	return &FileStatInfo{
		Name:       fi.Name(),
		Path:       path,
		Type:       fileType,
		Size:       fi.Size(),
		CreatedAt:  fi.ModTime(), // birth time not reliably available on Linux; use mod time
		ModifiedAt: fi.ModTime(),
	}, nil
}

// fileInfoFrom constructs a FileInfo from a name and os.FileInfo.
func fileInfoFrom(name string, fi os.FileInfo) FileInfo {
	fileType := "file"
	if fi.IsDir() {
		fileType = "directory"
	}
	return FileInfo{
		Name:    name,
		Size:    fi.Size(),
		IsDir:   fi.IsDir(),
		Type:    fileType,
		ModTime: fi.ModTime(),
	}
}

// copyFile copies a single file from src to dest, creating parent directories as needed.
func copyFile(src, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil { //nolint:gosec // The daemon runs as the sandbox user and the client chooses the path; 0o755 is the usual mode of a directory.
		return err
	}

	srcFile, err := os.Open(src) //nolint:gosec // The daemon runs as the sandbox user; src is the client's path or an entry below it.
	if err != nil {
		return err
	}
	defer srcFile.Close()

	srcInfo, err := srcFile.Stat()
	if err != nil {
		return err
	}

	destFile, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, srcInfo.Mode()) //nolint:gosec // The daemon runs as the sandbox user; dest is the client's path or an entry below it.
	if err != nil {
		return err
	}

	if _, err := io.Copy(destFile, srcFile); err != nil {
		_ = destFile.Close()
		return err
	}
	if err := destFile.Close(); err != nil {
		return err
	}
	return nil
}

// copyDir recursively copies a directory tree from src to dest.
func copyDir(src, dest string) error {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(dest, srcInfo.Mode()); err != nil {
		return err
	}

	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		srcPath := filepath.Join(src, entry.Name())
		destPath := filepath.Join(dest, entry.Name())

		if entry.IsDir() {
			if err := copyDir(srcPath, destPath); err != nil {
				return err
			}
		} else {
			if err := copyFile(srcPath, destPath); err != nil {
				return err
			}
		}
	}
	return nil
}

// isSameOrSubpath reports whether candidate is the same path as root or is nested under it.
func isSameOrSubpath(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}
