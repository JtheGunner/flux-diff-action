package sops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/JtheGunner/flux-diff-action/internal/gitrev"
)

// Reference is a HelmRelease or Kustomization that takes values from an
// encrypted object. flate 0.8 renders it with empty or placeholder values and
// does not say so.
type Reference struct {
	Kind      string
	Namespace string
	Name      string
	source    ref
}

// Source names the encrypted object as "Kind namespace/name".
func (r Reference) Source() string {
	if r.source.namespace == "" {
		return r.source.kind + " " + r.source.name
	}

	return r.source.kind + " " + r.source.namespace + "/" + r.source.name
}

// consumer is an object that can take values from others, and those others.
type consumer struct {
	ref
	sources []ref
}

// UnresolvedReferences lists the units that read an encrypted object for which
// supply, the files and directories passed to flate, has no stand-in. rendered
// is the output of `flate build`. A unit that no other unit renders is missing
// there, only its objects are not, so the files below manifests are read as well.
func UnresolvedReferences(ctx context.Context, root, manifests string, rendered []byte, supply []string) ([]Reference, error) {
	consumers, err := readConsumers(rendered)
	if err != nil {
		return nil, errors.New("cannot read the rendered manifests")
	}
	tree, err := scanWorkingTree(ctx, root, manifests)
	if err != nil {
		return nil, err
	}
	// The rendered form of a unit is the one that counts, and a file whose unit
	// rendered nothing is not in use.
	active := renderingUnits(rendered)
	built := len(consumers)
	for _, candidate := range tree.units {
		for _, unit := range active {
			isBuilt := slices.ContainsFunc(consumers[:built], func(c consumer) bool { return c.ref == unit })
			if !isBuilt && matches(unit, candidate.ref) {
				consumers = append(consumers, candidate.in(unit.namespace))
			}
		}
	}
	supplied, err := readSupply(supply)
	if err != nil {
		return nil, err
	}

	var references []Reference
	for _, unit := range consumers {
		for _, source := range unit.sources {
			if !tree.mayBeEncrypted(source) || slices.Contains(supplied, source) {
				continue
			}
			reference := Reference{Kind: unit.kind, Namespace: unit.namespace, Name: unit.name, source: source}
			if !slices.Contains(references, reference) {
				references = append(references, reference)
			}
		}
	}
	slices.SortFunc(references, func(a, b Reference) int {
		return strings.Compare(a.Kind+" "+a.Namespace+"/"+a.Name+" "+a.Source(), b.Kind+" "+b.Namespace+"/"+b.Name+" "+b.Source())
	})

	return references, nil
}

// workingTree holds what the files of a repository say, before anything is
// rendered.
type workingTree struct {
	encrypted []ref
	// readable holds the Secrets and ConfigMaps that are not encrypted.
	readable []ref
	units    []consumer
}

// mayBeEncrypted reports whether source can come from an encrypted object. A
// kustomization.yaml or a Kustomization can replace the namespace that a file
// states, so another one only counts as different when a readable object fits.
func (t workingTree) mayBeEncrypted(source ref) bool {
	sameName := slices.DeleteFunc(slices.Clone(t.encrypted), func(object ref) bool {
		return object.kind != source.kind || !matchesText(object.name, source.name)
	})
	if slices.ContainsFunc(sameName, func(object ref) bool {
		return object.namespace == "" || matchesText(object.namespace, source.namespace)
	}) {
		return true
	}

	return len(sameName) > 0 && !slices.Contains(t.readable, source)
}

var variablePattern = regexp.MustCompile(`\$\{[^}]*\}`)

// matchesText compares a name in a file with the rendered one. A variable that
// postBuild replaces matches any text.
func matchesText(written, rendered string) bool {
	if !strings.Contains(written, "${") {
		return written == rendered
	}
	parts := variablePattern.Split(written, -1)
	for i, part := range parts {
		parts[i] = regexp.QuoteMeta(part)
	}
	matched, err := regexp.MatchString("^"+strings.Join(parts, ".*")+"$", rendered)

	return err == nil && matched
}

// scanWorkingTree reads the objects of the whole repository and the units in the
// files below manifests.
func scanWorkingTree(ctx context.Context, root, manifests string) (workingTree, error) {
	below, err := relativeTo(root, manifests)
	if err != nil {
		return workingTree{}, err
	}
	files, err := gitrev.WorkingFiles(ctx, root)
	if err != nil {
		return workingTree{}, err
	}
	tree, err := os.OpenRoot(root)
	if err != nil {
		return workingTree{}, errors.New("cannot open the repository root")
	}
	defer func() { _ = tree.Close() }()

	found := objects{}
	var result workingTree
	for _, name := range files {
		file, err := readWorkingFile(tree, name)
		if err != nil {
			if isManifest(name) {
				return workingTree{}, err
			}
			continue
		}
		found.add(name, file.content)
		if !isManifest(name) {
			continue
		}
		units, readable := readFile(file.content)
		result.readable = append(result.readable, readable...)
		if below == "." || strings.HasPrefix(name, below+"/") {
			result.units = append(result.units, units...)
		}
	}

	for object := range found {
		result.encrypted = append(result.encrypted, object)
	}

	return result, nil
}

func relativeTo(root, dir string) (string, error) {
	realRoot, rootErr := filepath.EvalSymlinks(root)
	realDir, dirErr := filepath.EvalSymlinks(dir)
	if err := errors.Join(rootErr, dirErr); err != nil {
		return "", errors.New("cannot resolve the manifest path")
	}
	absolute, err := filepath.Abs(realDir)
	if err != nil {
		return "", errors.New("cannot resolve the manifest path")
	}
	relative, err := filepath.Rel(realRoot, absolute)
	if err != nil || !filepath.IsLocal(relative) {
		return "", errors.New("the manifest path is outside the repository")
	}

	return filepath.ToSlash(relative), nil
}

// unitGroups ends the API groups of HelmRelease and Kustomization.
const unitGroups = "toolkit.fluxcd.io"

// ownerPattern matches the labels that name the unit an object was rendered by.
var ownerPattern = regexp.MustCompile(`(?m)^\s+"?(helm|kustomize)\.toolkit\.fluxcd\.io/(name|namespace)"?: "?([^\s"]+)`)

// renderingUnits names the units that rendered at least one object.
func renderingUnits(rendered []byte) []ref {
	var units []ref
	for _, text := range bytes.Split(rendered, []byte("\n---")) {
		release, kustomization := ref{kind: "HelmRelease"}, ref{kind: "Kustomization"}
		for _, match := range ownerPattern.FindAllSubmatch(text, -1) {
			unit := &release
			if string(match[1]) == "kustomize" {
				unit = &kustomization
			}
			if string(match[2]) == "name" {
				unit.name = string(match[3])
			} else {
				unit.namespace = string(match[3])
			}
		}
		for _, unit := range []ref{release, kustomization} {
			if unit.name != "" && !slices.Contains(units, unit) {
				units = append(units, unit)
			}
		}
	}

	return units
}

// readFile returns the units and the readable Secrets and ConfigMaps in a file.
// Templates and other text that is not plain YAML hold none.
func readFile(content []byte) (units []consumer, readable []ref) {
	decoder := yaml.NewDecoder(bytes.NewReader(content))
	for {
		var node yaml.Node
		if err := decoder.Decode(&node); err != nil {
			return units, readable
		}
		if unit, ok := asConsumer(&node); ok {
			units = append(units, unit)
			continue
		}
		object := identify(&node, "")
		if (object.kind == "Secret" || object.kind == "ConfigMap") && !isEncrypted(&node) {
			readable = append(readable, object)
		}
	}
}

// readConsumers returns the HelmReleases and Kustomizations in the output of
// flate, also those that take no values.
func readConsumers(rendered []byte) ([]consumer, error) {
	var units []consumer
	for _, text := range bytes.Split(rendered, []byte("\n---")) {
		// Parsing every rendered object would be slow.
		if !bytes.Contains(text, []byte(unitGroups)) {
			continue
		}
		var node yaml.Node
		if err := yaml.Unmarshal(text, &node); err != nil {
			return nil, err
		}
		if unit, ok := asConsumer(&node); ok {
			units = append(units, unit)
		}
	}

	return units, nil
}

func asConsumer(node *yaml.Node) (consumer, bool) {
	unit := consumer{ref: identify(node, "")}
	group, _, _ := strings.Cut(scalar(child(node, "apiVersion")), "/")
	spec := child(node, "spec")
	var list *yaml.Node
	switch {
	case unit.kind == "HelmRelease" && group == "helm."+unitGroups:
		list = child(spec, "valuesFrom")
	case unit.kind == "Kustomization" && group == "kustomize."+unitGroups:
		list = child(child(spec, "postBuild"), "substituteFrom")
	default:
		return consumer{}, false
	}
	if list != nil {
		for _, item := range list.Content {
			item = resolveAlias(item)
			unit.sources = append(unit.sources, ref{kind: scalar(child(item, "kind")), name: scalar(child(item, "name"))})
		}
	}

	return unit.in(unit.namespace), true
}

// readSupply names the objects in the files and directories passed to flate.
func readSupply(paths []string) ([]ref, error) {
	var supplied []ref
	for _, name := range paths {
		// The configuration only accepts paths that stay in the repository. Links
		// below such a path are not followed: what they hold is not counted.
		root, err := filepath.EvalSymlinks(name)
		if err != nil {
			return nil, fmt.Errorf("cannot read the supply path %s", filepath.Base(name))
		}
		err = filepath.WalkDir(root, func(path string, item fs.DirEntry, err error) error {
			if err != nil || !item.Type().IsRegular() || (path != root && !isManifest(filepath.ToSlash(path))) {
				return err
			}
			content, err := readLimited(path)
			if err != nil {
				return err
			}
			decoder := yaml.NewDecoder(bytes.NewReader(content))
			for {
				var node yaml.Node
				if err := decoder.Decode(&node); errors.Is(err, io.EOF) {
					return nil
				} else if err != nil {
					return err
				}
				// An encrypted stand-in is as unreadable as the original.
				if !isEncrypted(&node) {
					supplied = append(supplied, identify(&node, ""))
				}
			}
		})
		if err != nil {
			return nil, fmt.Errorf("cannot read the supply path %s", filepath.Base(name))
		}
	}

	return supplied, nil
}

func readLimited(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()

	content, err := io.ReadAll(io.LimitReader(file, maxFileBytes+1))
	if err == nil && len(content) > maxFileBytes {
		err = gitrev.ErrTooLarge
	}

	return content, err
}

// in returns the consumer in a namespace that its file may leave out. Flux only
// reads sources in the namespace of the unit itself.
func (c consumer) in(namespace string) consumer {
	c.namespace = namespace
	c.sources = slices.Clone(c.sources)
	for i := range c.sources {
		c.sources[i].namespace = namespace
	}

	return c
}

// matches compares a rendered unit with one in a file, which may leave out the
// namespace.
func matches(rendered, written ref) bool {
	return rendered.kind == written.kind && rendered.name == written.name &&
		(rendered.namespace == written.namespace || written.namespace == "")
}
