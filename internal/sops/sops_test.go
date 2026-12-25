package sops

import (
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/JtheGunner/flux-diff-action/internal/model"
)

const macPrefix = "ENC[AES256_GCM,data:"

func secret(name, payload string) string {
	return "apiVersion: v1\nkind: Secret\nmetadata:\n  name: " + name + "\n  namespace: demo\n" +
		"stringData:\n  password: " + macPrefix + payload + ",type:str]\n" +
		"sops:\n  mac: " + macPrefix + payload + ",type:str]\n  version: 3.10.2\n"
}

// fullyEncrypted is a Secret encrypted without encrypted_regex.
func fullyEncrypted(payload string) string {
	value := macPrefix + payload + ",type:str]\n"

	return "apiVersion: " + value + "kind: " + value + "metadata:\n  name: " + value + "  namespace: " + value +
		"sops:\n  mac: " + value + "  version: 3.10.2\n"
}

// escaped is a Secret whose "sops" key and "ENC[" prefix never appear literally.
func escaped(name, payload string) string {
	value := `"\u0045NC[AES256_GCM,data:` + payload + `,type:str]"` + "\n"

	return "apiVersion: v1\nkind: Secret\nmetadata:\n  name: " + name + "\n  namespace: demo\n" +
		"stringData:\n  password: " + value + `"sop\x73":` + "\n  mac: " + value
}

// utf16LE encodes ASCII text as UTF-16 with a byte order mark.
func utf16LE(text string) string {
	var b strings.Builder
	b.WriteString("\xff\xfe")
	for i := range len(text) {
		b.WriteByte(text[i])
		b.WriteByte(0)
	}

	return b.String()
}

const plain = "apiVersion: v1\nkind: Secret\nmetadata:\n  name: db\n  namespace: demo\nstringData:\n  password: FAKE-DO-NOT-USE\n"

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()

	cmd := exec.Command("git", append([]string{
		"-c", "user.name=test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false",
	}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()

	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// changedBetween commits base, replaces the tree with head (uncommitted) and
// returns the reported changes as "status kind namespace/name".
// workingRepo returns a repository with untracked files.
func workingRepo(t *testing.T, files map[string]string) string {
	t.Helper()

	dir := t.TempDir()
	runGit(t, dir, "init", "-q", "-b", "main")
	writeFiles(t, dir, files)

	return dir
}

func changedBetween(t *testing.T, base, head map[string]string) []string {
	t.Helper()

	dir := t.TempDir()
	runGit(t, dir, "init", "-q", "-b", "main")
	writeFiles(t, dir, base)
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "--allow-empty", "-m", "base")
	for name := range base {
		top, _, _ := strings.Cut(name, "/")
		if err := os.RemoveAll(filepath.Join(dir, top)); err != nil {
			t.Fatal(err)
		}
	}
	writeFiles(t, dir, head)

	changes, err := Changes(context.Background(), dir, "HEAD")
	if err != nil {
		t.Fatalf("Changes: %v", err)
	}

	var got []string
	for _, c := range changes {
		got = append(got, strings.TrimSpace(string(c.Status)+" "+c.Kind+" "+c.Namespace+"/"+c.Name))
	}

	return got
}

func TestChanges(t *testing.T) {
	cases := map[string]struct {
		base, head map[string]string
		want       []string
	}{
		"changed": {
			map[string]string{"a.yaml": secret("db", "MQ==")},
			map[string]string{"a.yaml": secret("db", "Mg==")},
			[]string{"changed Secret demo/db"},
		},
		"added, untracked and outside the manifest path": {
			nil,
			map[string]string{"deep/er/a.yaml": secret("db", "MQ==")},
			[]string{"added Secret demo/db"},
		},
		"removed": {
			map[string]string{"a.yaml": secret("db", "MQ==")},
			nil,
			[]string{"removed Secret demo/db"},
		},
		"moved to another directory": {
			map[string]string{"a.yaml": secret("db", "MQ==")},
			map[string]string{"b/c.yaml": secret("db", "MQ==")},
			[]string{"moved Secret demo/db"},
		},
		"contents of two overlays swapped": {
			map[string]string{"x/a.yaml": secret("db", "MQ=="), "y/a.yaml": secret("db", "Mg==")},
			map[string]string{"x/a.yaml": secret("db", "Mg=="), "y/a.yaml": secret("db", "MQ==")},
			[]string{"changed Secret demo/db"},
		},
		"SOPS metadata behind an alias": {
			nil,
			map[string]string{"a.yaml": "x: &meta\n  mac: " + macPrefix + "MQ==]\nkind: Secret\nmetadata: {name: db, namespace: demo}\nsops: *meta\n"},
			[]string{"added Secret demo/db"},
		},
		"encrypted data in an unknown structure": {
			nil,
			map[string]string{"a.yaml": "kind: List\nitems:\n  - sops:\n      mac: " + macPrefix + "MQ==]\n"},
			[]string{"added File /a.yaml"},
		},
		"only one document of a file changed": {
			map[string]string{"a.yaml": secret("one", "MQ==") + "---\n" + secret("two", "MQ==")},
			map[string]string{"a.yaml": secret("one", "MQ==") + "---\n" + secret("two", "Mg==")},
			[]string{"changed Secret demo/two"},
		},
		"same name in two overlays, one changed": {
			map[string]string{"x/a.yaml": secret("db", "MQ=="), "y/a.yaml": secret("db", "Mg==")},
			map[string]string{"x/a.yaml": secret("db", "MQ=="), "y/a.yaml": secret("db", "Mw==")},
			[]string{"changed Secret demo/db"},
		},
		"encrypted in the head only": {
			map[string]string{"a.yaml": plain},
			map[string]string{"a.yaml": secret("db", "MQ==")},
			[]string{"added Secret demo/db"},
		},
		"files without a name use their path": {
			nil,
			map[string]string{
				"app.env":     "PASSWORD=" + macPrefix + "MQ==]\nsops_version=3.10.2\nsops_mac=" + macPrefix + "MQ==]\n",
				"app.ini":     "[db]\npassword = " + macPrefix + "MQ==]\n\n[sops]\nmac = " + macPrefix + "MQ==]\n",
				"values.yaml": "password: " + macPrefix + "MQ==]\nsops:\n  mac: " + macPrefix + "MQ==]\n",
				"blob.json":   `{"data": "` + macPrefix + `MQ==]", "sops": {"mac": "` + macPrefix + `MQ==]"}}`,
			},
			[]string{"added File /app.env", "added File /app.ini", "added File /blob.json", "added File /values.yaml"},
		},
		"encrypted file that is not valid YAML": {
			nil,
			map[string]string{"a.yaml": "a: [\n" + secret("db", "MQ==")},
			[]string{"added File /a.yaml"},
		},
		"names encrypted as well": {
			map[string]string{"a.yaml": fullyEncrypted("MQ==")},
			map[string]string{"a.yaml": fullyEncrypted("Mg==")},
			[]string{"changed File /a.yaml"},
		},
		"SOPS metadata without a checksum": {
			nil,
			map[string]string{"a.yaml": "kind: Secret\nstringData:\n  k: " + macPrefix + "MQ==]\nsops:\n  version: 3.10.2\n"},
			[]string{"added File /a.yaml"},
		},
		"unrecognised document next to a recognised one": {
			nil,
			map[string]string{"a.yaml": secret("db", "MQ==") + "---\nkind: Secret\nstringData:\n  k: " + macPrefix + "MQ==]\nsops: {}\n"},
			[]string{"added File /a.yaml", "added Secret demo/db"},
		},
		"directory replaced by a file": {
			map[string]string{"a/s.yaml": secret("db", "MQ=="), "b.yaml": secret("other", "MQ==")},
			map[string]string{"a": "x", "b.yaml": secret("other", "Mg==")},
			[]string{"removed Secret demo/db", "changed Secret demo/other"},
		},
		"file too large to read": {
			map[string]string{"b.yaml": secret("other", "MQ==")},
			map[string]string{"big.bin": strings.Repeat("x", maxFileBytes+1), "b.yaml": secret("other", "Mg==")},
			[]string{"unreadable File /big.bin", "changed Secret demo/other"},
		},
		"SOPS key and prefix written with escapes": {
			map[string]string{"a.yaml": escaped("db", "MQ==")},
			map[string]string{"a.yaml": escaped("db", "Mg=="), "b.yaml": escaped("new", "MQ==")},
			[]string{"changed Secret demo/db", "added Secret demo/new"},
		},
		"SOPS key split by an escaped line break": {
			nil,
			map[string]string{"a.yaml": strings.Replace(secret("db", "MQ=="), "\nsops:", "\n? \"so\\\n  ps\"\n:", 1)},
			[]string{"added Secret demo/db"},
		},
		"SOPS key as binary": {
			nil,
			map[string]string{"a.yaml": strings.Replace(secret("db", "MQ=="), "\nsops:", "\n!!binary c29wcw==:", 1)},
			[]string{"added Secret demo/db"},
		},
		"UTF-16": {
			map[string]string{"a.yaml": utf16LE(secret("db", "MQ=="))},
			map[string]string{"a.yaml": utf16LE(secret("db", "Mg=="))},
			[]string{"changed Secret demo/db"},
		},
		"escapes in a file that is not valid YAML": {
			nil,
			map[string]string{"a.yaml": "a: [\n" + escaped("db", "MQ==")},
			[]string{"added File /a.yaml"},
		},
		"other file extensions": {
			nil,
			map[string]string{
				"db.sops":         "kind: List\nitems:\n  - sops:\n      mac: " + macPrefix + "MQ==]\n",
				"secret.yaml.enc": secret("db", "MQ=="),
				"seed.sh":         "cat <<YAML\n" + secret("db", "MQ==") + "YAML\n",
			},
			[]string{"added File /db.sops", "added Secret demo/db"},
		},
		"escapes without SOPS": {
			nil,
			map[string]string{"a.yaml": plain + "note: \"\\u0045NC[ is a prefix\"\n", "b.json": `{"kind": "ConfigMap", "data": {"a": "\\d+!"}}`},
			nil,
		},
		"large binary without encrypted files": {
			nil,
			map[string]string{"big.bin": strings.Repeat("x", maxFileBytes+1)},
			nil,
		},
		"large manifest without encrypted files": {
			nil,
			map[string]string{"big.yaml": strings.Repeat("x", maxFileBytes+1)},
			[]string{"unreadable File /big.yaml"},
		},
		"encrypted file that became too large": {
			map[string]string{"app.env": "sops_mac=" + macPrefix + "MQ==]\n"},
			map[string]string{"app.env": strings.Repeat("x", maxFileBytes+1)},
			[]string{"unreadable File /app.env"},
		},
		"changed and rewritten with escapes": {
			map[string]string{"a.yaml": secret("db", "MQ==")},
			map[string]string{"a.yaml": escaped("db", "Mg==")},
			[]string{"changed Secret demo/db"},
		},
		"checksum as a binary scalar": {
			nil,
			map[string]string{"a.yaml": "kind: Secret\nmetadata: {name: db, namespace: demo}\nsops:\n  mac: !!binary " +
				base64.StdEncoding.EncodeToString([]byte(macPrefix+"MQ==]")) + "\n"},
			[]string{"added Secret demo/db"},
		},
		"escaped JSON that is not valid YAML": {
			nil,
			map[string]string{"a.json": `{"x": "\ud83d\ude00", "\u0073ops": {"mac": "\u0045NC[MQ==]"}}`},
			[]string{"added File /a.json"},
		},
		"name encrypted and escaped": {
			nil,
			map[string]string{"a.yaml": "kind: Secret\nmetadata:\n  name: \"\\x45NC[MQ==]\"\nsops:\n  mac: " + macPrefix + "MQ==]\n"},
			[]string{"added File /a.yaml"},
		},
		"escapes and templates without SOPS": {
			nil,
			map[string]string{
				"a.yaml":           "kind: ConfigMap\nmetadata: {name: a}\ndata: {x: \"a\\tb\", y: !!binary AAEC}\n",
				"templates/b.yaml": "{{- if .x }}\na: \"\\n\"\n{{ end }}\n",
				"image.png":        "\x89PNG\r\n\x1a\n\x00\x00",
			},
			nil,
		},
		"plain Secret and documentation": {
			nil,
			map[string]string{
				"a.yaml":    plain,
				"README.md": "# SOPS\n\n```yaml\nsops:\n  mac: " + macPrefix + "MQ==]\n```\n",
			},
			nil,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := changedBetween(t, tc.base, tc.head); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("changes = %q, want %q", got, tc.want)
			}
		})
	}
}

// Symlinks are never followed: a pull request can point them anywhere. Since
// kustomize does follow them, a changed one can swap encrypted files unseen.
func TestChanges_ChangedSymlink(t *testing.T) {
	outside := t.TempDir()
	writeFiles(t, outside, map[string]string{"s.yaml": secret("outside", "MQ==")})

	cases := map[string]struct {
		files              map[string]string
		oldTarget, newLink string
		want               []Change
	}{
		"file": {
			map[string]string{"one": secret("one", "MQ=="), "two": secret("two", "MQ==")}, "one", "two",
			[]Change{{Status: model.StatusChanged, Kind: "Symlink", Name: "current"}},
		},
		"directory": {
			map[string]string{"one/s.yaml": secret("db", "MQ=="), "two/s.yaml": secret("db", "Mg==")}, "one", "two",
			[]Change{{Status: model.StatusChanged, Kind: "Symlink", Name: "current"}},
		},
		"new and outside the repository": {
			map[string]string{"one": secret("one", "MQ==")}, "", filepath.Join(outside, "s.yaml"),
			[]Change{{Status: model.StatusAdded, Kind: "Symlink", Name: "current"}},
		},
		"removed": {
			map[string]string{"one": secret("one", "MQ==")}, "one", "",
			[]Change{{Status: model.StatusRemoved, Kind: "Symlink", Name: "current"}},
		},
		"no encrypted file in the repository": {
			map[string]string{"one": plain, "two": plain}, "one", "two", nil,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			link := filepath.Join(dir, "current")
			runGit(t, dir, "init", "-q", "-b", "main")
			writeFiles(t, dir, tc.files)
			if tc.oldTarget != "" {
				if err := os.Symlink(tc.oldTarget, link); err != nil {
					t.Fatal(err)
				}
			}
			runGit(t, dir, "add", "-A")
			runGit(t, dir, "commit", "-q", "-m", "base")
			if tc.oldTarget != "" {
				if err := os.Remove(link); err != nil {
					t.Fatal(err)
				}
			}
			if tc.newLink != "" {
				if err := os.Symlink(tc.newLink, link); err != nil {
					t.Fatal(err)
				}
			}

			got, err := Changes(context.Background(), dir, "HEAD")
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("changes = %+v, err = %v, want %+v", got, err, tc.want)
			}
		})
	}
}

func TestChanges_DirectoryReplacedByASymlink(t *testing.T) {
	outside := t.TempDir()
	writeFiles(t, outside, map[string]string{"s.yaml": secret("db", "MQ==")})
	dir := t.TempDir()
	runGit(t, dir, "init", "-q", "-b", "main")
	writeFiles(t, dir, map[string]string{"a/s.yaml": secret("db", "MQ=="), "b.yaml": secret("other", "MQ==")})
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "base")
	if err := os.RemoveAll(filepath.Join(dir, "a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "a")); err != nil {
		t.Fatal(err)
	}

	got, err := Changes(context.Background(), dir, "HEAD")
	want := []Change{
		{Status: model.StatusRemoved, Kind: "Secret", Namespace: "demo", Name: "db"},
		{Status: model.StatusAdded, Kind: "Symlink", Name: "a"},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("changes = %+v, err = %v, want %+v", got, err, want)
	}
}

func TestChanges_UnknownRevisionIsAnError(t *testing.T) {
	dir := t.TempDir()
	runGit(t, dir, "init", "-q", "-b", "main")

	for _, rev := range []string{"no-such-revision", "--output=x", ""} {
		if _, err := Changes(context.Background(), dir, rev); err == nil {
			t.Errorf("revision %q: want an error", rev)
		}
	}
}

func TestAnyEncrypted(t *testing.T) {
	for name, tc := range map[string]struct {
		files map[string]string
		want  bool
	}{
		"encrypted":                             {map[string]string{"x/a.yaml": secret("db", "MQ==")}, true},
		"encrypted, written with escapes":       {map[string]string{"a.yaml": escaped("db", "MQ==")}, true},
		"plain":                                 {map[string]string{"a.yaml": plain}, false},
		"large binary without encrypted files":  {map[string]string{"big.bin": strings.Repeat("x", maxFileBytes+1)}, false},
		"large manifest that cannot be checked": {map[string]string{"big.yaml": strings.Repeat("x", maxFileBytes+1)}, true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := AnyEncrypted(context.Background(), workingRepo(t, tc.files))
			if err != nil || got != tc.want {
				t.Errorf("AnyEncrypted = %t, %v, want %t", got, err, tc.want)
			}
		})
	}
}
