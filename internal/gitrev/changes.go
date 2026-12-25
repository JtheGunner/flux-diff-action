package gitrev

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// maxListingBytes bounds a list of changed or existing files.
const maxListingBytes = 32 << 20

// ErrTooLarge means that something is larger than the caller allows.
var ErrTooLarge = errors.New("exceeds the limit")

// ChangedFile is a file that may differ between a revision and the working
// tree.
type ChangedFile struct {
	// Path is relative to the repository root, with forward slashes.
	Path string
	// BaseObject names the blob in the revision; empty when the revision holds
	// neither a regular file nor a symlink at Path.
	BaseObject string
	// BaseIsSymlink says that BaseObject holds the target of a symlink.
	BaseIsSymlink bool
}

// ChangedFiles lists the files that differ between rev and the working tree of
// the repository at root, including untracked files that are not ignored. A file
// whose timestamp changed can be listed although its content is the same.
func ChangedFiles(ctx context.Context, root, rev string) ([]ChangedFile, error) {
	if err := validateRev(rev); err != nil {
		return nil, err
	}

	// diff-index is plumbing: it ignores the user's diff settings and never runs
	// an external diff or textconv program.
	listing, err := git(ctx, root, root, maxListingBytes,
		"diff-index", "--raw", "-z", "--no-renames", "--no-abbrev", "--ignore-submodules=all", rev, "--")
	if err != nil {
		return nil, fmt.Errorf("list the files changed since the base revision: %w", err)
	}
	files, err := parseRawDiff(listing)
	if err != nil {
		return nil, err
	}

	untracked, err := git(ctx, root, root, maxListingBytes, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return nil, fmt.Errorf("list untracked files: %w", err)
	}
	seen := make(map[string]bool, len(files))
	for _, file := range files {
		seen[file.Path] = true
	}
	for _, name := range splitNames(untracked) {
		// A file removed from the index but still on disk is in both lists.
		if !seen[name] {
			files = append(files, ChangedFile{Path: name})
		}
	}

	return files, nil
}

// WorkingFiles lists the tracked files and the untracked files that are not
// ignored in the working tree at root.
func WorkingFiles(ctx context.Context, root string) ([]string, error) {
	listing, err := git(ctx, root, root, maxListingBytes, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return nil, fmt.Errorf("list the files of the working tree: %w", err)
	}

	return splitNames(listing), nil
}

// ReadObject returns the content of a blob from ChangedFiles, up to limit
// bytes; a larger blob is an ErrTooLarge.
func ReadObject(ctx context.Context, root, object string, limit int64) ([]byte, error) {
	if err := validateRev(object); err != nil {
		return nil, err
	}

	return git(ctx, root, root, limit, "cat-file", "blob", object)
}

// parseRawDiff parses "git diff-index --raw -z" records:
// ":<old mode> <new mode> <old object> <new object> <status>" NUL "<path>" NUL.
func parseRawDiff(listing []byte) ([]ChangedFile, error) {
	parts := splitNames(listing)
	if len(parts)%2 != 0 {
		return nil, errors.New("unexpected git diff-index output")
	}

	files := make([]ChangedFile, 0, len(parts)/2)
	for i := 0; i < len(parts); i += 2 {
		fields := strings.Fields(strings.TrimPrefix(parts[i], ":"))
		if !strings.HasPrefix(parts[i], ":") || len(fields) != 5 {
			return nil, errors.New("unexpected git diff-index output")
		}

		file := ChangedFile{Path: parts[i+1]}
		switch fields[0] {
		case "100644", "100755":
			file.BaseObject = fields[2]
		case "120000":
			file.BaseObject = fields[2]
			file.BaseIsSymlink = true
		}
		files = append(files, file)
	}

	return files, nil
}

func splitNames(listing []byte) []string {
	text := strings.TrimSuffix(string(listing), "\x00")
	if text == "" {
		return nil
	}

	return strings.Split(text, "\x00")
}
