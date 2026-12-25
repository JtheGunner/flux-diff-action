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
	"encoding/base64"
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
	"strconv"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/JtheGunner/flux-diff-action/internal/gitrev"
	"github.com/JtheGunner/flux-diff-action/internal/model"
)

// maxFileBytes bounds how much of one changed file is read. A larger file is
// reported as unreadable when it can matter, see Changes.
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

// StatusUnreadable marks a changed file that could not be compared.
const StatusUnreadable model.Status = "unreadable"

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
	// Links, which are not followed, and large files, which are probably just
	// binaries, matter only in a repository with encrypted files.
	var links, large, unreadable []Change
	for _, file := range files {
		// One file that cannot be read must not hide the changes in the others.
		old, oldErr := readBaseFile(ctx, root, file)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		now, nowErr := readWorkingFile(tree, file.Path)
		if oldErr != nil || nowErr != nil {
			change := Change{Status: StatusUnreadable, Kind: kindFile, Name: file.Path}
			readable := objects{}
			readable.add(file.Path, old.content)
			readable.add(file.Path, now.content)
			if isManifest(file.Path) || len(readable) > 0 || !onlyTooLarge(oldErr, nowErr) {
				unreadable = append(unreadable, change)
			} else {
				large = append(large, change)
			}
			continue
		}

		base.add(file.Path, old.content)
		head.add(file.Path, now.content)
		if status := linkStatus(old.linkTarget, now.linkTarget); status != "" {
			links = append(links, Change{Status: status, Kind: KindSymlink, Name: file.Path})
		}
	}

	changes := append(unreadable, compare(base, head)...)
	if len(links)+len(large) > 0 {
		encrypted, err := AnyEncrypted(ctx, root)
		if err != nil {
			return nil, err
		}
		if encrypted {
			changes = slices.Concat(large, changes, links)
		}
	}

	return changes, nil
}

// onlyTooLarge reports whether nothing but the size kept a file from being read.
func onlyTooLarge(errs ...error) bool {
	for _, err := range errs {
		if err != nil && !errors.Is(err, gitrev.ErrTooLarge) {
			return false
		}
	}

	return true
}

// entry is the content of a regular file or the target of a symlink. Both are
// empty when the path does not exist or is something else.
type entry struct {
	content    []byte
	linkTarget string
}

func readBaseFile(ctx context.Context, root string, file gitrev.ChangedFile) (entry, error) {
	if file.BaseObject == "" {
		return entry{}, nil
	}

	content, err := gitrev.ReadObject(ctx, root, file.BaseObject, maxFileBytes)
	if err != nil {
		return entry{}, fmt.Errorf("read %s from the base revision: %w", file.Path, err)
	}
	if file.BaseIsSymlink {
		return entry{linkTarget: string(content)}, nil
	}

	return entry{content: content}, nil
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
// file. A manifest that cannot be read counts as one.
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
		file, err := readWorkingFile(tree, name)
		if err != nil {
			if isManifest(name) {
				return true, nil
			}
			continue
		}
		found := objects{}
		found.add(name, file.content)
		if len(found) > 0 {
			return true, nil
		}
	}

	return false, nil
}

// readWorkingFile reads a path of the working tree without following symlinks.
func readWorkingFile(tree *os.Root, name string) (entry, error) {
	// A file below something that is no longer a directory is gone. Reading it
	// would go through a symlink that replaced the directory.
	for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
		info, err := tree.Lstat(filepath.FromSlash(parent))
		if err == nil && !info.IsDir() {
			return entry{}, nil
		}
	}

	local := filepath.FromSlash(name)
	info, err := tree.Lstat(local)
	if errors.Is(err, fs.ErrNotExist) {
		return entry{}, nil
	}
	if err != nil {
		return entry{}, fmt.Errorf("cannot read %s", name)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		target, err := tree.Readlink(local)
		if err != nil {
			return entry{}, fmt.Errorf("cannot read %s", name)
		}

		return entry{linkTarget: target}, nil
	}
	if !info.Mode().IsRegular() {
		return entry{}, nil
	}

	file, err := tree.Open(local)
	if err != nil {
		return entry{}, fmt.Errorf("cannot read %s", name)
	}
	defer func() { _ = file.Close() }()

	content, err := io.ReadAll(io.LimitReader(file, maxFileBytes+1))
	if err != nil {
		return entry{}, fmt.Errorf("cannot read %s", name)
	}
	if len(content) > maxFileBytes {
		return entry{}, fmt.Errorf("%s: %w of %d bytes", name, gitrev.ErrTooLarge, maxFileBytes)
	}

	return entry{content: content}, nil
}

// add records the encrypted objects of one file.
func (o objects) add(name string, content []byte) {
	if !mayBeEncrypted(content) {
		return
	}

	recognised, unknown := 0, false
	decoder := yaml.NewDecoder(bytes.NewReader(content))
	for {
		var node yaml.Node
		err := decoder.Decode(&node)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			// The rest of the file cannot be read as objects, so only its text is
			// left to look at. Other files, such as scripts, may just mention SOPS.
			unknown = unknown || (isManifest(name) && looksEncrypted(plainText(content)))
			break
		}

		switch {
		case isEncrypted(&node):
			raw, err := yaml.Marshal(&node)
			if err != nil {
				raw = content
			}
			o.put(identify(&node, name), name, string(raw))
			recognised++
		case (isManifest(name) || isCollection(&node)) && looksEncrypted(scalars(&node)):
			unknown = true
		}
	}

	// Whatever looks encrypted but was not recognised is reported as a whole
	// file instead of being dropped.
	if unknown || (recognised == 0 && flatMACPattern.Match(content)) {
		o.put(ref{kind: kindFile, name: name}, name, string(content))
	}
}

// mayBeEncrypted is a cheap test that spares most files the parsing.
func mayBeEncrypted(content []byte) bool {
	return looksEncrypted(content) || hidesText(content)
}

// hidesText reports whether a text search in a YAML file can miss something
// because of escapes (\), tags such as !!binary or UTF-16 (NUL bytes).
func hidesText(content []byte) bool {
	return bytes.ContainsAny(content, "\\!\x00")
}

// looksEncrypted is a test that every SOPS file passes once it is decoded. Text
// about SOPS can pass it too.
func looksEncrypted(content []byte) bool {
	return bytes.Contains(content, []byte(ciphertextPrefix)) && bytes.Contains(content, []byte("sops"))
}

// escapePattern matches the YAML and JSON escapes that can stand for a letter
// or a bracket, and the escaped line break that joins two lines.
var escapePattern = regexp.MustCompile(`\\(?:x[0-9a-fA-F]{2}|u[0-9a-fA-F]{4}|U[0-9a-fA-F]{8}|\r?\n[ \t]*)`)

// plainText approximates the decoded text of a file that cannot be parsed.
func plainText(content []byte) []byte {
	return escapePattern.ReplaceAllFunc(bytes.ReplaceAll(content, []byte{0}, nil), func(escape []byte) []byte {
		code, err := strconv.ParseUint(string(escape[2:]), 16, 32)
		if err != nil {
			return nil
		}

		return utf8.AppendRune(nil, rune(code))
	})
}

// scalars joins the decoded keys and values of a document. Aliases are not
// followed: their target is part of the same document.
func scalars(node *yaml.Node) []byte {
	var text []byte
	if node.Kind == yaml.ScalarNode {
		text = append([]byte(value(node)), '\n')
	}
	for _, child := range node.Content {
		text = append(text, scalars(child)...)
	}

	return text
}

// value is the text of a scalar, decoded when it is tagged as binary.
func value(node *yaml.Node) string {
	if node.ShortTag() == "!!binary" {
		if decoded, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(node.Value), "")); err == nil {
			return string(decoded)
		}
	}

	return node.Value
}

func isCollection(document *yaml.Node) bool {
	return len(document.Content) > 0 && document.Content[0].Kind != yaml.ScalarNode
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

	return mac != nil && mac.Kind == yaml.ScalarNode && strings.HasPrefix(value(mac), ciphertextPrefix)
}

// identify names the object in a document, or the file when it has no readable
// name.
func identify(root *yaml.Node, file string) ref {
	metadata := child(root, "metadata")
	object := ref{
		kind:      scalar(child(root, "kind")),
		namespace: scalar(child(metadata, "namespace")),
		name:      scalar(child(metadata, "name")),
	}
	// Without encrypted_regex SOPS encrypts these fields as well. Ciphertext is
	// no name and must not be shown.
	encrypted := strings.Contains(object.kind+object.namespace+object.name, ciphertextPrefix)
	if object.kind == "" || object.name == "" || encrypted {
		return ref{kind: kindFile, name: file}
	}

	return object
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
		if value(node.Content[i]) == key {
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

	return value(node)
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
