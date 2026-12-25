package sops

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const release = "---\napiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: app\n  namespace: demo\n" +
	"spec:\n  valuesFrom:\n  - kind: Secret\n    name: db\n"

const looseKustomization = "apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata: {name: apps, namespace: demo}\n" +
	"spec: {postBuild: {substituteFrom: [{kind: Secret, name: db}]}}\n"

// renderedByApps is what the loose Kustomization renders.
const renderedByApps = "---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  labels:\n    kustomize.toolkit.fluxcd.io/name: apps\n" +
	"    kustomize.toolkit.fluxcd.io/namespace: demo\n  name: web\n  namespace: demo\n"

func TestUnresolvedReferences(t *testing.T) {
	const viaRelease = "HelmRelease demo/app reads Secret demo/db"
	const viaApps = "Kustomization demo/apps reads Secret demo/db"
	noNamespace := strings.NewReplacer("\n  namespace: demo", "").Replace

	for name, tc := range map[string]struct {
		files    map[string]string
		rendered string
		supply   string
		want     []string
	}{
		"HelmRelease":                                       {map[string]string{"a.yaml": secret("db", "MQ==")}, release, "", []string{viaRelease}},
		"encrypted without a namespace":                     {map[string]string{"a.yaml": noNamespace(secret("db", "MQ=="))}, release, "", []string{viaRelease}},
		"encrypted, namespace set elsewhere":                {map[string]string{"a.yaml": strings.Replace(secret("db", "MQ=="), "namespace: demo", "namespace: other", 1)}, release, "", []string{viaRelease}},
		"encrypted in another namespace, plain in this one": {map[string]string{"a.yaml": strings.Replace(secret("db", "MQ=="), "namespace: demo", "namespace: other", 1), "b.yaml": plain}, release, "", nil},
		"encrypted, name and namespace with variables": {
			map[string]string{"a.yaml": strings.NewReplacer("name: db", "name: d${X:=b}", "namespace: demo", "namespace: ${NS}").Replace(secret("db", "MQ=="))}, release, "", []string{viaRelease},
		},
		"encrypted, other name with variables": {map[string]string{"a.yaml": strings.Replace(secret("db", "MQ=="), "name: db", "name: ${X}-web", 1)}, release, "", nil},
		"not encrypted":                        {map[string]string{"a.yaml": plain}, release, "", nil},
		"supplied":                             {map[string]string{"a.yaml": secret("db", "MQ==")}, release, plain, nil},
		"supplied without a namespace":         {map[string]string{"a.yaml": secret("db", "MQ==")}, release, noNamespace(plain), []string{viaRelease}},
		"supplied for another namespace, unit without one": {
			map[string]string{"a.yaml": secret("db", "MQ=="), "clusters/apps.yaml": strings.Replace(looseKustomization, ", namespace: demo", "", 1)},
			renderedByApps, strings.Replace(plain, "namespace: demo", "namespace: other", 1), []string{viaApps},
		},
		"same name built in another namespace": {
			map[string]string{"a.yaml": secret("db", "MQ=="), "clusters/apps.yaml": strings.Replace(looseKustomization, ", namespace: demo", "", 1)},
			renderedByApps + "---\napiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata: {name: apps, namespace: other}\n", "", []string{viaApps},
		},
		"unit written with escapes": {
			map[string]string{"a.yaml": secret("db", "MQ=="), "clusters/apps.yaml": strings.Replace(looseKustomization, "kustomize.toolkit.fluxcd.io/v1", `"kustomize.toolkit.flux\u0063d.io/v1"`, 1)},
			renderedByApps, "", []string{viaApps},
		},
		"unit in UTF-16":                  {map[string]string{"a.yaml": secret("db", "MQ=="), "clusters/apps.yaml": utf16LE("a: b\n---\n" + looseKustomization)}, renderedByApps, "", []string{viaApps}},
		"unit before invalid YAML":        {map[string]string{"a.yaml": secret("db", "MQ=="), "clusters/apps.yaml": looseKustomization + "---\na: [\n"}, renderedByApps, "", []string{viaApps}},
		"another Secret supplied":         {map[string]string{"a.yaml": secret("db", "MQ==")}, release, strings.Replace(plain, "name: db", "name: other", 1), []string{viaRelease}},
		"encrypted ConfigMap":             {map[string]string{"a.yaml": strings.Replace(secret("db", "MQ=="), "kind: Secret", "kind: ConfigMap", 1)}, strings.Replace(release, "kind: Secret", "kind: ConfigMap", 1), "", []string{"HelmRelease demo/app reads ConfigMap demo/db"}},
		"Kustomization that is not built": {map[string]string{"a.yaml": secret("db", "MQ=="), "clusters/apps.yaml": looseKustomization}, renderedByApps, "", []string{viaApps}},
		"outside the manifest path":       {map[string]string{"a.yaml": secret("db", "MQ=="), "other/apps.yaml": looseKustomization}, renderedByApps, "", nil},
		"file that no unit uses":          {map[string]string{"a.yaml": secret("db", "MQ=="), "clusters/off.yaml": release, "clusters/apps.yaml": looseKustomization}, strings.ReplaceAll(renderedByApps, ": demo", ": other"), "", nil},
		"file overridden when rendered": {
			map[string]string{"a.yaml": secret("db", "MQ=="), "clusters/app.yaml": noNamespace(release)},
			strings.Replace(release, "name: db", "name: plain", 1), "", nil,
		},
		"named once": {map[string]string{"a.yaml": secret("db", "MQ=="), "clusters/app.yaml": release}, release + "  - kind: Secret\n    name: db\n    valuesKey: b\n", "", []string{viaRelease}},
		"other kinds with the same field": {
			map[string]string{"a.yaml": secret("db", "MQ==")},
			strings.Replace(release, "helm.toolkit.fluxcd.io/v2", "example.invalid/v1", 1), "", nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := workingRepo(t, tc.files)
			if err := os.MkdirAll(filepath.Join(dir, "clusters"), 0o755); err != nil {
				t.Fatal(err)
			}
			var supply []string
			if tc.supply != "" {
				path := filepath.Join(t.TempDir(), "supply.yaml")
				if err := os.WriteFile(path, []byte(tc.supply), 0o600); err != nil {
					t.Fatal(err)
				}
				supply = []string{path}
			}

			found, err := UnresolvedReferences(context.Background(), dir, filepath.Join(dir, "clusters"), []byte(tc.rendered), supply)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, r := range found {
				got = append(got, r.Kind+" "+r.Namespace+"/"+r.Name+" reads "+r.Source())
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("references = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestUnresolvedReferences_UnreadableInputIsAnError(t *testing.T) {
	dir := workingRepo(t, map[string]string{"a.yaml": secret("db", "MQ==")})

	if _, err := UnresolvedReferences(context.Background(), dir, dir, []byte(release+"  broken: [\n"), nil); err == nil {
		t.Error("rendered output that cannot be parsed must be an error")
	}
	if _, err := UnresolvedReferences(context.Background(), dir, dir, []byte(release), []string{filepath.Join(dir, "missing.yaml")}); err == nil {
		t.Error("a supply file that cannot be read must be an error")
	}
}

func TestReadSupply(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"a/db.yaml": plain, "a/notes.txt": "a: [", "other.yaml": strings.Replace(plain, "name: db", "name: linked", 1)})
	if err := os.Symlink("../other.yaml", filepath.Join(dir, "a", "link.yaml")); err != nil {
		t.Fatal(err)
	}

	got, err := readSupply([]string{filepath.Join(dir, "a")})
	if want := []ref{{kind: "Secret", namespace: "demo", name: "db"}}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("supplied = %+v, %v, want %+v", got, err, want)
	}

	writeFiles(t, dir, map[string]string{"big.yaml": strings.Repeat("#", maxFileBytes+1)})
	if _, err := readSupply([]string{filepath.Join(dir, "big.yaml")}); err == nil {
		t.Error("a supply file above the limit must be an error")
	}
}
