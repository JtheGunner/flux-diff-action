// Package sops finds SOPS-encrypted objects that differ between a base
// revision and the working tree. It never decrypts anything: it compares
// ciphertext and reports only the kind, namespace and name of an object.
//
// flate does not report such changes itself: flux-diff always runs it with
// Secrets skipped, and flate 0.8 then does not mention encrypted Secrets at all.
package sops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/JtheGunner/flux-diff-action/internal/gitrev"
	"github.com/JtheGunner/flux-diff-action/internal/model"
)

// maxFileBytes bounds how much of one changed file is read. A larger file is an
// error, never silently skipped.
const maxFileBytes = 32 << 20

// kindFile is the kind of an encrypted file that holds no named object, for
// example a dotenv file for a secretGenerator. Its name is the file path.
const kindFile = "File"

const ciphertextPrefix = "ENC["

// flatMACPattern matches the SOPS checksum in dotenv ("sops_mac=ENC[") and ini
// ("mac = ENC[") files, which have no document structure to look at.
var flatMACPattern = regexp.MustCompile(`(?m)^\s*(?:sops_)?mac\s*=\s*"?ENC\[`)

// Change is one encrypted object that differs between base and head.
type Change struct {
	Status    model.Status
	Kind      string
	Namespace string
	Name      string
}

type ref struct {
	kind, namespace, name string
}

// objects maps each encrypted object to its raw encrypted documents. One ref
// can have several, for example the same Secret in two cluster overlays.
type objects map[ref][]string

// Changes lists the encrypted objects that differ between rev and the working
// tree of the repository at root, in a stable order. It covers the whole
// repository including untracked files, like flate does: a Kustomization below
// the manifest path can point anywhere in it.
func Changes(ctx context.Context, root, rev string) ([]Change, error) {
	files, err := gitrev.ChangedFiles(ctx, root, rev)
	if err != nil {
		return nil, err
	}

	tree, err := os.OpenRoot(root)
	if err != nil {
		return nil, errors.New("cannot open the repository root")
	}
	defer func() { _ = tree.Close() }()

	base, head := objects{}, objects{}
	for _, file := range files {
		if file.BaseObject != "" {
			content, err := gitrev.ReadObject(ctx, root, file.BaseObject, maxFileBytes)
			if err != nil {
				return nil, fmt.Errorf("read %s from the base revision: %w", file.Path, err)
			}
			base.add(file.Path, content)
		}

		content, err := readWorkingFile(tree, file.Path)
		if err != nil {
			return nil, err
		}
		head.add(file.Path, content)
	}

	return compare(base, head), nil
}

// AnyEncrypted reports whether the working tree at root holds an encrypted
// file.
func AnyEncrypted(ctx context.Context, root string) (bool, error) {
	files, err := gitrev.WorkingFiles(ctx, root)
	if err != nil {
		return false, err
	}

	tree, err := os.OpenRoot(root)
	if err != nil {
		return false, errors.New("cannot open the repository root")
	}
	defer func() { _ = tree.Close() }()

	for _, name := range files {
		content, err := readWorkingFile(tree, name)
		if err != nil {
			return false, err
		}
		found := objects{}
		found.add(name, content)
		if len(found) > 0 {
			return true, nil
		}
	}

	return false, nil
}

// readWorkingFile returns nil for a file that does not exist or is not a
// regular file. Symlinks are followed only inside the repository.
func readWorkingFile(tree *os.Root, name string) ([]byte, error) {
	local := filepath.FromSlash(name)

	info, err := tree.Stat(local)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read %s", name)
	}

	file, err := tree.Open(local)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s", name)
	}
	defer func() { _ = file.Close() }()

	content, err := io.ReadAll(io.LimitReader(file, maxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("cannot read %s", name)
	}
	if len(content) > maxFileBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", name, maxFileBytes)
	}

	return content, nil
}

// add records the encrypted objects of one file.
func (o objects) add(name string, content []byte) {
	if !bytes.Contains(content, []byte(ciphertextPrefix)) || !bytes.Contains(content, []byte("mac")) {
		return
	}

	found := 0
	decoder := yaml.NewDecoder(bytes.NewReader(content))
	for {
		var document yaml.Node
		err := decoder.Decode(&document)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			// The rest of the file cannot be read as objects, so the file as a
			// whole stands in for them.
			if isManifest(name) && bytes.Contains(content, []byte("sops")) {
				o.put(ref{kind: kindFile, name: name}, string(content))
				found++
			}
			break
		}
		if !isEncrypted(&document) {
			continue
		}

		raw, err := yaml.Marshal(&document)
		if err != nil {
			raw = content
		}
		o.put(identify(&document, name), string(raw))
		found++
	}

	if found == 0 && flatMACPattern.Match(content) {
		o.put(ref{kind: kindFile, name: name}, string(content))
	}
}

func (o objects) put(key ref, content string) {
	o[key] = append(o[key], content)
}

func isManifest(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".yaml", ".yml", ".json":
		return true
	default:
		return false
	}
}

// isEncrypted reports whether a document carries SOPS metadata: a top-level
// "sops" mapping with an encrypted checksum.
func isEncrypted(document *yaml.Node) bool {
	mac := child(child(document, "sops"), "mac")

	return mac != nil && mac.Kind == yaml.ScalarNode && strings.HasPrefix(mac.Value, ciphertextPrefix)
}

// identify names the object in a document, or the file when it holds none.
func identify(document *yaml.Node, file string) ref {
	metadata := child(document, "metadata")
	kind, name := scalar(child(document, "kind")), scalar(child(metadata, "name"))
	if kind == "" || name == "" {
		return ref{kind: kindFile, name: file}
	}

	return ref{kind: kind, namespace: scalar(child(metadata, "namespace")), name: name}
}

func child(node *yaml.Node, key string) *yaml.Node {
	if node != nil && node.Kind == yaml.DocumentNode && len(node.Content) > 0 {
		node = node.Content[0]
	}
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}

	return nil
}

func scalar(node *yaml.Node) string {
	if node == nil || node.Kind != yaml.ScalarNode {
		return ""
	}

	return node.Value
}

func compare(base, head objects) []Change {
	var changes []Change
	add := func(key ref, status model.Status) {
		changes = append(changes, Change{Status: status, Kind: key.kind, Namespace: key.namespace, Name: key.name})
	}

	for key, now := range head {
		before, existed := base[key]
		switch {
		case !existed:
			add(key, model.StatusAdded)
		case !sameContents(before, now):
			add(key, model.StatusChanged)
		}
	}
	for key := range base {
		if _, exists := head[key]; !exists {
			add(key, model.StatusRemoved)
		}
	}

	sort.Slice(changes, func(i, j int) bool {
		a, b := changes[i], changes[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}

		return a.Name < b.Name
	})

	return changes
}

func sameContents(a, b []string) bool {
	left, right := slices.Clone(a), slices.Clone(b)
	slices.Sort(left)
	slices.Sort(right)

	return slices.Equal(left, right)
}
