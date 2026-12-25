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
