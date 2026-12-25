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
	encrypted, loose, err := scanWorkingTree(ctx, root, manifests)
	if err != nil {
		return nil, err
	}
	// The rendered form of a unit is the one that counts, and a file whose unit
	// rendered nothing is not in use.
	active := renderingUnits(rendered)
	built := len(consumers)
	for _, candidate := range loose {
		isBuilt := slices.ContainsFunc(consumers[:built], func(c consumer) bool { return matches(c.ref, candidate.ref) })
		if !isBuilt && containsMatch(active, candidate.ref) {
			consumers = append(consumers, candidate)
		}
	}
	supplied, err := readSupply(supply)
	if err != nil {
		return nil, err
	}

	var references []Reference
	for _, unit := range consumers {
		for _, source := range unit.sources {
			if !containsMatch(encrypted, source) || containsMatch(supplied, source) {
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

// scanWorkingTree returns the encrypted objects of the whole repository and the
// units in the files below manifests.
func scanWorkingTree(ctx context.Context, root, manifests string) ([]ref, []consumer, error) {
	below, err := relativeTo(root, manifests)
	if err != nil {
		return nil, nil, err
	}
	files, err := gitrev.WorkingFiles(ctx, root)
	if err != nil {
		return nil, nil, err
	}
	tree, err := os.OpenRoot(root)
	if err != nil {
		return nil, nil, errors.New("cannot open the repository root")
	}
	defer func() { _ = tree.Close() }()

	found := objects{}
	var units []consumer
	for _, name := range files {
		file, err := readWorkingFile(tree, name)
		if err != nil {
			if isManifest(name) {
				return nil, nil, err
			}
			continue
		}
		found.add(name, file.content)
		if isManifest(name) && (below == "." || strings.HasPrefix(name, below+"/")) {
			// Templates and other files that are not plain YAML hold no units.
			if fromFile, err := readConsumers(file.content); err == nil {
				units = append(units, fromFile...)
			}
		}
	}

	encrypted := make([]ref, 0, len(found))
	for object := range found {
		encrypted = append(encrypted, object)
	}

	return encrypted, units, nil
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

// readConsumers returns the HelmReleases and Kustomizations in a stream of YAML
// documents, also those that take no values.
func readConsumers(content []byte) ([]consumer, error) {
	var units []consumer
	for _, text := range bytes.Split(content, []byte("\n---")) {
		// Parsing every rendered object would be slow.
		if !bytes.Contains(text, []byte("toolkit.fluxcd.io")) {
			continue
		}
		var node yaml.Node
		if err := yaml.Unmarshal(text, &node); err != nil {
			return nil, err
		}

		group, _, _ := strings.Cut(scalar(child(&node, "apiVersion")), "/")
		spec := child(&node, "spec")
		var list *yaml.Node
		switch unit := identify(&node, ""); {
		case unit.kind == "HelmRelease" && group == "helm.toolkit.fluxcd.io":
			list = child(spec, "valuesFrom")
		case unit.kind == "Kustomization" && group == "kustomize.toolkit.fluxcd.io":
			list = child(child(spec, "postBuild"), "substituteFrom")
		default:
			continue
		}
		units = append(units, newConsumer(identify(&node, ""), list))
	}

	return units, nil
}

func newConsumer(unit ref, list *yaml.Node) consumer {
	result := consumer{ref: unit}
	if list == nil {
		return result
	}
	for _, item := range list.Content {
		item = resolveAlias(item)
		// Flux only reads sources in the namespace of the unit itself.
		result.sources = append(result.sources, ref{
			kind: scalar(child(item, "kind")), namespace: unit.namespace, name: scalar(child(item, "name")),
		})
	}

	return result
}

// readSupply names the objects in the files and directories passed to flate.
func readSupply(paths []string) ([]ref, error) {
	var supplied []ref
	for _, root := range paths {
		err := filepath.WalkDir(root, func(path string, item fs.DirEntry, err error) error {
			if err != nil || item.IsDir() || (path != root && !isManifest(filepath.ToSlash(path))) {
				return err
			}
			content, err := os.ReadFile(path)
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
			return nil, fmt.Errorf("cannot read the supply path %s", filepath.Base(root))
		}
	}

	return supplied, nil
}

func containsMatch(candidates []ref, wanted ref) bool {
	return slices.ContainsFunc(candidates, func(candidate ref) bool { return matches(candidate, wanted) })
}

// matches compares two objects. A file may leave out the namespace, which a
// kustomization.yaml then sets, so a missing one matches any.
func matches(a, b ref) bool {
	return a.kind == b.kind && a.name == b.name &&
		(a.namespace == b.namespace || a.namespace == "" || b.namespace == "")
}
