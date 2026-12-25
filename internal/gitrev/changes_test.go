package gitrev

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const (
	oldObject  = "1111111111111111111111111111111111111111"
	newObject  = "2222222222222222222222222222222222222222"
	zeroObject = "0000000000000000000000000000000000000000"
)

func TestParseRawDiff(t *testing.T) {
	record := func(oldMode, newMode, before, after, status, path string) string {
		return ":" + oldMode + " " + newMode + " " + before + " " + after + " " + status + "\x00" + path + "\x00"
	}

	for name, tc := range map[string]struct {
		listing string
		want    []ChangedFile
	}{
		"empty":    {"", []ChangedFile{}},
		"modified": {record("100644", "100644", oldObject, zeroObject, "M", "a.yaml"), []ChangedFile{{Path: "a.yaml", BaseObject: oldObject}}},
		"executable": {
			record("100755", "100755", oldObject, zeroObject, "M", "run.sh"),
			[]ChangedFile{{Path: "run.sh", BaseObject: oldObject}},
		},
		"added":   {record("000000", "100644", zeroObject, newObject, "A", "a.yaml"), []ChangedFile{{Path: "a.yaml"}}},
		"deleted": {record("100644", "000000", oldObject, zeroObject, "D", "a.yaml"), []ChangedFile{{Path: "a.yaml", BaseObject: oldObject}}},
		"symlink replaced by a file": {
			record("120000", "100644", oldObject, zeroObject, "T", "link"),
			[]ChangedFile{{Path: "link", BaseObject: oldObject, BaseIsSymlink: true}},
		},
		"submodule has no blob": {
			record("160000", "100644", oldObject, zeroObject, "T", "module"),
			[]ChangedFile{{Path: "module"}},
		},
		"path with spaces, a newline and a leading colon": {
			record("100644", "100644", oldObject, zeroObject, "M", ":a b\nc.yaml") +
				record("100644", "100644", oldObject, zeroObject, "M", "d.yaml"),
			[]ChangedFile{{Path: ":a b\nc.yaml", BaseObject: oldObject}, {Path: "d.yaml", BaseObject: oldObject}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := parseRawDiff([]byte(tc.listing))
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("files = %+v, err = %v, want %+v", got, err, tc.want)
			}
		})
	}
}

func TestParseRawDiff_UnexpectedOutputIsAnError(t *testing.T) {
	header := ":100644 100644 " + oldObject + " " + newObject + " M"
	for name, listing := range map[string]string{
		"record without a path": header + "\x00",
		"missing colon":         strings.TrimPrefix(header, ":") + "\x00a.yaml\x00",
		"missing field":         ":100644 100644 " + oldObject + " M\x00a.yaml\x00",
		"not a record":          "fatal\x00a.yaml\x00",
	} {
		if files, err := parseRawDiff([]byte(listing)); err == nil {
			t.Errorf("%s: files = %+v, want an error", name, files)
		}
	}
}

func paths(files []ChangedFile) []string {
	var result []string
	for _, file := range files {
		result = append(result, file.Path)
	}
	slices.Sort(result)

	return result
}

func TestChangedFiles_ListsTrackedAndUntrackedChanges(t *testing.T) {
	dir := newRepo(t)
	write(t, dir, ".gitignore", "ignored\n")
	write(t, dir, "same", "same")
	write(t, dir, "changed", "before")
	write(t, dir, "deleted", "gone")
	write(t, dir, "untracked now", "x")
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "base")

	write(t, dir, "changed", "after!")
	write(t, dir, "new", "new")
	write(t, dir, "ignored", "ignored")
	runGit(t, dir, "rm", "-q", "--cached", "untracked now")
	if err := os.Remove(filepath.Join(dir, "deleted")); err != nil {
		t.Fatal(err)
	}

	files, err := ChangedFiles(context.Background(), dir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := paths(files), []string{"changed", "deleted", "new", "untracked now"}; !reflect.DeepEqual(got, want) {
		t.Errorf("paths = %q, want %q", got, want)
	}
	for _, file := range files {
		if file.Path != "changed" {
			continue
		}
		content, err := ReadObject(context.Background(), dir, file.BaseObject, 100)
		if err != nil || string(content) != "before" {
			t.Errorf("base content = %q, err = %v", content, err)
		}
		if _, err := ReadObject(context.Background(), dir, file.BaseObject, 2); !errors.Is(err, ErrTooLarge) {
			t.Errorf("a blob above the limit: err = %v, want ErrTooLarge", err)
		}
	}
}

func TestChangedFiles_MergeConflictIsListedOnce(t *testing.T) {
	dir := newRepo(t)
	write(t, dir, "a.yaml", "base\n")
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "base")
	runGit(t, dir, "checkout", "-q", "-b", "other")
	write(t, dir, "a.yaml", "theirs\n")
	runGit(t, dir, "commit", "-q", "-am", "theirs")
	runGit(t, dir, "checkout", "-q", "-")
	write(t, dir, "a.yaml", "ours\n")
	runGit(t, dir, "commit", "-q", "-am", "ours")
	merge := exec.Command("git", "-c", "user.name=test", "-c", "user.email=test@example.invalid", "merge", "-q", "other")
	merge.Dir = dir
	if err := merge.Run(); err == nil {
		t.Fatal("want a merge conflict")
	}

	files, err := ChangedFiles(context.Background(), dir, "HEAD")
	if err != nil || len(files) != 1 || files[0].Path != "a.yaml" || files[0].BaseObject == "" {
		t.Errorf("files = %+v, err = %v, want a.yaml once with its base object", files, err)
	}
	working, err := WorkingFiles(context.Background(), dir)
	if err != nil || !reflect.DeepEqual(slices.Compact(working), []string{"a.yaml"}) {
		t.Errorf("working files = %q, err = %v", working, err)
	}
}

func TestChangedFiles_SubmoduleReplacedByAFileHasNoBaseObject(t *testing.T) {
	dir := newRepo(t)
	runGit(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+oldObject+",module")
	runGit(t, dir, "commit", "-q", "-m", "base")
	write(t, dir, "module", "a file now")
	runGit(t, dir, "add", "module")

	files, err := ChangedFiles(context.Background(), dir, "HEAD")
	if want := []ChangedFile{{Path: "module"}}; err != nil || !reflect.DeepEqual(files, want) {
		t.Errorf("files = %+v, err = %v, want %+v", files, err, want)
	}
}
