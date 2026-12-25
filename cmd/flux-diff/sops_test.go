package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sopsSecret returns a Secret in the shape SOPS writes. The payload is fake.
func sopsSecret(name, payload string) string {
	return `apiVersion: v1
kind: Secret
metadata:
  name: ` + name + `
  namespace: demo
stringData:
  password: ENC[AES256_GCM,data:` + payload + `,iv:RkFLRQ==,tag:RkFLRQ==,type:str]
sops:
  lastmodified: "2026-01-01T00:00:00Z"
  mac: ENC[AES256_GCM,data:` + payload + `,iv:RkFLRQ==,tag:RkFLRQ==,type:str]
  version: 3.10.2
`
}

// sopsRepo commits one encrypted Secret and returns the repository.
func sopsRepo(t *testing.T) string {
	t.Helper()

	repo := t.TempDir()
	writeFile(t, repo, "secret.yaml", sopsSecret("db", "RkFLRS1ETy1OT1QtVVNFLTE="))
	gitIn(t, repo, "init", "-q", "-b", "main")
	gitIn(t, repo, "add", ".")
	gitIn(t, repo, "commit", "-q", "-m", "base")

	return repo
}

// flate 0.8 no longer mentions encrypted Secrets that are skipped in the
// output, so its result alone would read as "no changes".
func TestCLI_ChangedSOPSSecret_IsReportedAsPartial(t *testing.T) {
	repo := sopsRepo(t)
	writeFile(t, repo, "secret.yaml", sopsSecret("db", "RkFLRS1ETy1OT1QtVVNFLTI="))
	binary := fakeFlate(t, "no-changes.json", "", "0")

	for _, outputFormat := range []string{"markdown", "text", "json"} {
		t.Run(outputFormat, func(t *testing.T) {
			out, err := execute(t, "--flate-binary", binary, "--path", repo, "--base", "HEAD", "--format", outputFormat)
			if err != nil {
				t.Fatalf("a changed SOPS Secret must not fail the run: %v", err)
			}
			for _, want := range []string{"SOPSUnreadable", "demo", "db"} {
				if !strings.Contains(out, want) {
					t.Errorf("output lacks %q:\n%s", want, out)
				}
			}
			if strings.Contains(out, "No manifest changes") || strings.Contains(out, "RkFLRS1") {
				t.Errorf("output reads as clean or shows ciphertext:\n%s", out)
			}
		})
	}

	_, err := execute(t, "--flate-binary", binary, "--path", repo, "--base", "HEAD", "--strict")
	if err == nil || !strings.Contains(err.Error(), "result is partial") {
		t.Errorf("--strict error = %v, want a partial result", err)
	}
}

func TestCLI_MovedSecretAndChangedSymlink_SayWhatHappened(t *testing.T) {
	repo := sopsRepo(t)
	if err := os.Rename(filepath.Join(repo, "secret.yaml"), filepath.Join(repo, "moved.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("moved.yaml", filepath.Join(repo, "link.yaml")); err != nil {
		t.Fatal(err)
	}
	binary := fakeFlate(t, "no-changes.json", "", "0")

	out, err := execute(t, "--flate-binary", binary, "--path", repo, "--base", "HEAD")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, want := range []string{
		"Secret demo/db: SOPS-encrypted data moved to another file",
		"Symlink link.yaml: symlink added; it is not followed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestCLI_UnchangedSOPSSecret_IsNotMentioned(t *testing.T) {
	binary := fakeFlate(t, "no-changes.json", "", "0")

	out, err := execute(t, "--flate-binary", binary, "--path", sopsRepo(t), "--base", "HEAD", "--strict")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "No manifest changes") || strings.Contains(out, "SOPS") {
		t.Errorf("an unchanged Secret must not add a notice:\n%s", out)
	}
}

func TestCLI_FlateAlreadyNamesTheSecret_NoSecondNotice(t *testing.T) {
	repo := emptyRepo(t)
	// The same Secret as in the stderr fixture.
	writeFile(t, repo, "secret.yaml", sopsSecret("demo-credentials", "RkFLRQ=="))
	binary := fakeFlate(t, "changes.json", "stderr-warnings.txt", "0")

	out, err := execute(t, "--flate-binary", binary, "--path", repo, "--base", "HEAD")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := strings.Count(out, "Secret demo/demo-credentials"); got != 1 {
		t.Errorf("Secret named %d times, want once:\n%s", got, out)
	}
}

func TestCLI_SOPSCheckImpossible_IsNeverClean(t *testing.T) {
	cases := map[string][]string{
		"unknown base revision": {"--base", "no-such-revision"},
		"no base given":         nil,
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			binary := fakeFlate(t, "no-changes.json", "", "0")

			out, err := execute(t, append([]string{"--flate-binary", binary, "--path", sopsRepo(t)}, args...)...)
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			if !strings.Contains(out, "SOPSUnreadable") || strings.Contains(out, "No manifest changes") {
				t.Errorf("a skipped SOPS check must be reported:\n%s", out)
			}
		})
	}
}

func TestCLI_NoBaseAndNoSOPSFiles_StaysClean(t *testing.T) {
	repo := t.TempDir()
	gitIn(t, repo, "init", "-q", "-b", "main")
	writeFile(t, repo, "plain.yaml", "kind: ConfigMap\n")
	binary := fakeFlate(t, "no-changes.json", "", "0")

	out, err := execute(t, "--flate-binary", binary, "--path", repo, "--strict")
	if err != nil || !strings.Contains(out, "No manifest changes") {
		t.Errorf("err = %v, output:\n%s", err, out)
	}
}

// flate 0.8 renders a unit that reads an encrypted Secret with empty values and
// prints no warning.
func TestCLI_UnitReadsSOPSSecret_IsPartialUntilSupplied(t *testing.T) {
	repo := sopsRepo(t)
	t.Setenv("FAKE_FLATE_BUILD_STDOUT", writeFile(t, t.TempDir(), "build.yaml", `---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata: {name: app, namespace: demo}
spec:
  values: {token: FAKE-DO-NOT-USE-build}
  valuesFrom: [{kind: Secret, name: db}]
`))
	run := func() (string, error) {
		return execute(t, "--flate-binary", fakeFlate(t, "changes.json", "", "0"), "--path", repo, "--base", "HEAD", "--format", "text", "--strict")
	}

	out, err := run()
	if err == nil || !strings.Contains(err.Error(), "result is partial") {
		t.Errorf("--strict error = %v, want a partial result", err)
	}
	if !strings.Contains(out, "HelmRelease demo/app: reads the SOPS-encrypted Secret demo/db") || strings.Contains(out, "FAKE-DO-NOT-USE-build") {
		t.Errorf("want a notice without values:\n%s", out)
	}

	writeFile(t, repo, "supply.yaml", "apiVersion: v1\nkind: Secret\nmetadata: {name: db, namespace: demo}\nstringData: {password: \"\"}\n")
	writeFile(t, repo, ".flux-diff.yaml", "supply: [supply.yaml]\n")
	if out, err := run(); err != nil || strings.Contains(out, "SOPS") {
		t.Errorf("a supplied Secret needs no notice: %v\n%s", err, out)
	}
}

func TestCLI_RepositoryInsidePath_DoesNotHideSOPSChanges(t *testing.T) {
	repo := sopsRepo(t)
	apps := filepath.Join(repo, "apps")
	if err := os.Mkdir(apps, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, apps, "init", "-q", "-b", "main")
	gitIn(t, apps, "commit", "-q", "--allow-empty", "-m", "other")
	writeFile(t, repo, "secret.yaml", sopsSecret("db", "RkFLRS1ETy1OT1QtVVNFLTI="))

	t.Setenv("GITHUB_WORKSPACE", repo)
	out, err := execute(t, "--flate-binary", fakeFlate(t, "no-changes.json", "", "0"), "--path", apps, "--base", "HEAD")
	if err != nil || !strings.Contains(out, "Secret demo/db") {
		t.Errorf("the change in the trusted repository is missing: %v\n%s", err, out)
	}
}

func TestCLI_ChangedEncryptedUnitThatReadsASecret_IsStillReported(t *testing.T) {
	repo := sopsRepo(t)
	unit := "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata: {name: app, namespace: demo}\nspec:\n  valuesFrom: [{kind: Secret, name: db}]\n"
	writeFile(t, repo, "release.yaml", unit+"sops:\n  mac: ENC[AES256_GCM,data:RkFLRQ==,type:str]\n")
	t.Setenv("FAKE_FLATE_BUILD_STDOUT", writeFile(t, t.TempDir(), "build.yaml", unit))

	out, err := execute(t, "--flate-binary", fakeFlate(t, "no-changes.json", "", "0"), "--path", repo, "--base", "HEAD", "--format", "text")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, want := range []string{"HelmRelease demo/app: reads the SOPS-encrypted", "HelmRelease demo/app: SOPS-encrypted data added"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestCLI_BuildOutputTooLarge_KeepsTheDiff(t *testing.T) {
	const notice = "could not be determined"
	huge := filepath.Join(t.TempDir(), "build.yaml")
	writeFile(t, filepath.Dir(huge), "build.yaml", "")
	// A sparse file just above the limit for flate output.
	if err := os.Truncate(huge, 256<<20+1); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_FLATE_BUILD_STDOUT", huge)
	t.Setenv("FAKE_FLATE_BUILD_STDERR", fixtureAbs(t, "build-stderr-broken.txt"))
	t.Setenv("FAKE_FLATE_BUILD_EXIT", "1")

	for name, tc := range map[string]struct {
		repo string
		want bool
	}{"with SOPS": {sopsRepo(t), true}, "without SOPS": {emptyRepo(t), false}} {
		out, err := execute(t, "--flate-binary", fakeFlate(t, "changes.json", "", "0"), "--path", tc.repo, "--base", "HEAD", "--format", "text")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !strings.Contains(out, "ConfigMap demo/demo-app") || !strings.Contains(out, "broken-app") || strings.Contains(out, notice) != tc.want {
			t.Errorf("%s: want the diff, the broken unit and notice = %t:\n%s", name, tc.want, out)
		}
	}
}
