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
	noNamespace := strings.NewReplacer("\n  namespace: demo", "").Replace

	for name, tc := range map[string]struct {
		files    map[string]string
		rendered string
		supply   string
		want     []string
	}{
		"HelmRelease":                     {map[string]string{"a.yaml": secret("db", "MQ==")}, release, "", []string{viaRelease}},
		"encrypted without a namespace":   {map[string]string{"a.yaml": noNamespace(secret("db", "MQ=="))}, release, "", []string{viaRelease}},
		"encrypted in another namespace":  {map[string]string{"a.yaml": strings.Replace(secret("db", "MQ=="), "namespace: demo", "namespace: other", 1)}, release, "", nil},
		"not encrypted":                   {map[string]string{"a.yaml": plain}, release, "", nil},
		"supplied":                        {map[string]string{"a.yaml": secret("db", "MQ==")}, release, plain, nil},
		"another Secret supplied":         {map[string]string{"a.yaml": secret("db", "MQ==")}, release, strings.Replace(plain, "name: db", "name: other", 1), []string{viaRelease}},
		"encrypted ConfigMap":             {map[string]string{"a.yaml": strings.Replace(secret("db", "MQ=="), "kind: Secret", "kind: ConfigMap", 1)}, strings.Replace(release, "kind: Secret", "kind: ConfigMap", 1), "", []string{"HelmRelease demo/app reads ConfigMap demo/db"}},
		"Kustomization that is not built": {map[string]string{"a.yaml": secret("db", "MQ=="), "clusters/apps.yaml": looseKustomization}, renderedByApps, "", []string{"Kustomization demo/apps reads Secret demo/db"}},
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
