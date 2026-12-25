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

// KindSymlink is the kind of a changed symlink in a repository with encrypted
// files. Its name is the path of the link.
const KindSymlink = "Symlink"

// StatusMoved marks an encrypted object whose content is the same but whose
// file path differs. It can matter: the file may now belong to another cluster.
const StatusMoved model.Status = "moved"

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

// document is one encrypted document and the file that holds it.
type document struct {
	path, content string
}

// objects maps each encrypted object to its documents. One ref can have
// several, for example the same Secret in two cluster overlays.
type objects map[ref][]document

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
	var links []Change
	for _, file := range files {
		var before []byte
		if file.BaseObject != "" {
			before, err = gitrev.ReadObject(ctx, root, file.BaseObject, maxFileBytes)
			if err != nil {
				return nil, fmt.Errorf("read %s from the base revision: %w", file.Path, err)
			}
		}
		oldTarget := ""
		if file.BaseIsSymlink {
			oldTarget = string(before)
		} else {
			base.add(file.Path, before)
		}

		now, newTarget, err := readWorkingFile(tree, file.Path)
		if err != nil {
			return nil, err
		}
		head.add(file.Path, now)

		if status := linkStatus(oldTarget, newTarget); status != "" {
			links = append(links, Change{Status: status, Kind: KindSymlink, Name: file.Path})
		}
	}

	changes := compare(base, head)
	if len(links) > 0 {
		// Links are not followed, so what a changed link does to encrypted files
		// is unknown. Without any encrypted file there is nothing to report.
		encrypted, err := AnyEncrypted(ctx, root)
		if err != nil {
			return nil, err
		}
		if encrypted {
			changes = append(changes, links...)
		}
	}

	return changes, nil
}

func linkStatus(before, now string) model.Status {
	switch {
	case before == now:
		return ""
	case before == "":
		return model.StatusAdded
	case now == "":
		return model.StatusRemoved
	default:
		return model.StatusChanged
	}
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
		content, _, err := readWorkingFile(tree, name)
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

// readWorkingFile returns the content of a regular file, or the target of a
// symlink, which is never followed. Both are empty when the path does not exist
// or is something else.
func readWorkingFile(tree *os.Root, name string) (content []byte, linkTarget string, err error) {
	local := filepath.FromSlash(name)

	info, err := tree.Lstat(local)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("cannot read %s", name)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		target, err := tree.Readlink(local)
		if err != nil {
			return nil, "", fmt.Errorf("cannot read %s", name)
		}

		return nil, target, nil
	}
	if !info.Mode().IsRegular() {
		return nil, "", nil
	}

	file, err := tree.Open(local)
	if err != nil {
		return nil, "", fmt.Errorf("cannot read %s", name)
	}
	defer func() { _ = file.Close() }()

	content, err = io.ReadAll(io.LimitReader(file, maxFileBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("cannot read %s", name)
	}
	if len(content) > maxFileBytes {
		return nil, "", fmt.Errorf("%s exceeds %d bytes", name, maxFileBytes)
	}

	return content, "", nil
}

// add records the encrypted objects of one file.
func (o objects) add(name string, content []byte) {
	if !bytes.Contains(content, []byte(ciphertextPrefix)) || !bytes.Contains(content, []byte("mac")) {
		return
	}

	found, unreadable := 0, false
	decoder := yaml.NewDecoder(bytes.NewReader(content))
	for {
		var node yaml.Node
		err := decoder.Decode(&node)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			// The rest of the file cannot be read as objects.
			unreadable = true
			break
		}
		if !isEncrypted(&node) {
			continue
		}

		raw, err := yaml.Marshal(&node)
		if err != nil {
			raw = content
		}
		o.put(identify(&node, name), name, string(raw))
		found++
	}

	// Whatever looks encrypted but was not recognised is reported as a whole
	// file instead of being dropped.
	unknown := isManifest(name) && bytes.Contains(content, []byte("sops")) && (unreadable || found == 0)
	if unknown || (found == 0 && flatMACPattern.Match(content)) {
		o.put(ref{kind: kindFile, name: name}, name, string(content))
	}
}

func (o objects) put(key ref, path, content string) {
	o[key] = append(o[key], document{path: path, content: content})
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
func isEncrypted(root *yaml.Node) bool {
	mac := child(child(root, "sops"), "mac")

	return mac != nil && mac.Kind == yaml.ScalarNode && strings.HasPrefix(mac.Value, ciphertextPrefix)
}

// identify names the object in a document, or the file when it holds none.
func identify(root *yaml.Node, file string) ref {
	metadata := child(root, "metadata")
	kind, name := scalar(child(root, "kind")), scalar(child(metadata, "name"))
	if kind == "" || name == "" {
		return ref{kind: kindFile, name: file}
	}

	return ref{kind: kind, namespace: scalar(child(metadata, "namespace")), name: name}
}

func child(node *yaml.Node, key string) *yaml.Node {
	if node != nil && node.Kind == yaml.DocumentNode && len(node.Content) > 0 {
		node = node.Content[0]
	}
	node = resolveAlias(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return resolveAlias(node.Content[i+1])
		}
	}

	return nil
}

func resolveAlias(node *yaml.Node) *yaml.Node {
	if node != nil && node.Kind == yaml.AliasNode {
		return node.Alias
	}

	return node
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
		default:
			if status := documentStatus(before, now); status != "" {
				add(key, status)
			}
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

// documentStatus compares the documents of one object file by file, so that
// two overlays swapping their contents count as a change.
func documentStatus(before, now []document) model.Status {
	path := func(d document) string { return d.path }
	content := func(d document) string { return d.content }
	both := func(d document) string { return d.path + "\x00" + d.content }

	switch {
	case sameSet(before, now, both):
		return ""
	case sameSet(before, now, content) && !sameSet(before, now, path):
		return StatusMoved
	default:
		return model.StatusChanged
	}
}

func sameSet(a, b []document, key func(document) string) bool {
	keys := func(documents []document) []string {
		result := make([]string, len(documents))
		for i, d := range documents {
			result[i] = key(d)
		}
		slices.Sort(result)

		return result
	}

	return slices.Equal(keys(a), keys(b))
}
