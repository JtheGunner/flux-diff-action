// Package fluxdiffaction_test holds static checks of the composite action
// definition, which cannot run outside GitHub Actions.
package fluxdiffaction_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type actionFile struct {
	Runs struct {
		Using string `yaml:"using"`
		Steps []struct {
			Name string            `yaml:"name"`
			If   string            `yaml:"if"`
			Uses string            `yaml:"uses"`
			Run  string            `yaml:"run"`
			Env  map[string]string `yaml:"env"`

			ContinueOnError string `yaml:"continue-on-error"`
		} `yaml:"steps"`
	} `yaml:"runs"`
	Inputs map[string]struct {
		Required bool   `yaml:"required"`
		Default  string `yaml:"default"`
	} `yaml:"inputs"`
}

func loadAction(t *testing.T) (actionFile, string) {
	t.Helper()

	data, err := os.ReadFile("action.yml")
	if err != nil {
		t.Fatalf("read action.yml: %v", err)
	}
	var action actionFile
	if err := yaml.Unmarshal(data, &action); err != nil {
		t.Fatalf("parse action.yml: %v", err)
	}

	return action, string(data)
}

func TestAction_RunScriptsHaveNoExpressions(t *testing.T) {
	action, _ := loadAction(t)

	if action.Runs.Using != "composite" || len(action.Runs.Steps) == 0 {
		t.Fatalf("action is not a composite action with steps")
	}
	for _, step := range action.Runs.Steps {
		if strings.Contains(step.Run, "${{") {
			t.Errorf("step %q interpolates an expression inside run:; pass it through env:", step.Name)
		}
	}
}

func TestAction_UsesArePinnedToCommitSHAs(t *testing.T) {
	action, _ := loadAction(t)
	pinned := regexp.MustCompile(`^[\w.-]+/[\w./-]+@[0-9a-f]{40}$`)

	for _, step := range action.Runs.Steps {
		if step.Uses == "" || step.Uses == "./" {
			continue
		}
		if !pinned.MatchString(step.Uses) {
			t.Errorf("step %q uses %q, want a full commit SHA", step.Name, step.Uses)
		}
	}
}

func TestWorkflows_UsesArePinnedToCommitSHAsWithVersionComment(t *testing.T) {
	files, err := filepath.Glob(".github/workflows/*.y*ml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no workflow files found: %v", err)
	}
	usesLine := regexp.MustCompile(`^\s*(?:-\s+)?uses:\s*(\S+)(.*)$`)
	pinned := regexp.MustCompile(`^[\w.-]+/[\w./-]+@[0-9a-f]{40}$`)
	versionComment := regexp.MustCompile(`^\s+#\s*v\d+\.\d+\.\d+\s*$`)

	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for number, line := range strings.Split(string(data), "\n") {
			match := usesLine.FindStringSubmatch(line)
			if match == nil || match[1] == "./" {
				continue
			}
			if !pinned.MatchString(match[1]) || !versionComment.MatchString(match[2]) {
				t.Errorf("%s:%d: %q must be pinned to a full commit SHA with a trailing # vX.Y.Z comment", file, number+1, strings.TrimSpace(line))
			}
		}
	}
}

func TestAction_TokenOnlyReachesTheVerifyAndCommentSteps(t *testing.T) {
	action, raw := loadAction(t)

	tokenVariable := map[string]string{"Verify flux-diff provenance": "GH_TOKEN", "Post comment": "GITHUB_TOKEN"}
	for _, step := range action.Runs.Steps {
		for key, value := range step.Env {
			hasToken := strings.Contains(value, "github.token")
			if want := key == tokenVariable[step.Name]; hasToken != want {
				t.Errorf("step %q: %s holds the token = %v, want %v", step.Name, key, hasToken, want)
			}
		}
	}
	if strings.Count(raw, "github.token")+strings.Count(raw, "secrets.") != len(tokenVariable) {
		t.Errorf("the token must be referenced exactly %d times", len(tokenVariable))
	}
	if strings.Contains(raw, "pull_request_target") && !strings.HasPrefix(strings.TrimSpace(commentLineWith(raw, "pull_request_target")), "#") {
		t.Error("pull_request_target may only be mentioned in a comment")
	}
}

func TestAction_VersionIsRequiredAndFailOnErrorDefaultsOff(t *testing.T) {
	action, _ := loadAction(t)

	if !action.Inputs["version"].Required {
		t.Error("version must be required")
	}
	if action.Inputs["fail-on-error"].Default != "false" || action.Inputs["max-comment-size"].Default != "65000" {
		t.Error("unexpected defaults for fail-on-error or max-comment-size")
	}
	if action.Inputs["flate-timeout"].Default != "10m" {
		t.Error("flate-timeout must default to 10m")
	}
}

func commentLineWith(text, needle string) string {
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, needle) {
			return line
		}
	}

	return ""
}

// stepRun is the observable result of executing one action step script.
type stepRun struct {
	exitCode int
	stdout   string
	stderr   string // only filled when the script failed
	output   string // content of $GITHUB_OUTPUT
	summary  string // content of $GITHUB_STEP_SUMMARY
}

// runStep executes the run: script of the named step with bash. The runner
// temp directory holds a stub flux-diff that exits with stubExit and a
// comment.md body.
func runStep(t *testing.T, name string, stubExit int, env map[string]string) stepRun {
	t.Helper()

	action, _ := loadAction(t)
	script := ""
	for _, step := range action.Runs.Steps {
		if step.Name == name {
			script = step.Run
		}
	}
	if script == "" {
		t.Fatalf("no step named %q", name)
	}

	temp := t.TempDir()
	dir := filepath.Join(temp, "flux-diff-action")
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o750); err != nil {
		t.Fatal(err)
	}
	stub := fmt.Sprintf("#!/bin/sh\nexit %d\n", stubExit)
	if err := os.WriteFile(filepath.Join(dir, "bin", "flux-diff"), []byte(stub), 0o700); err != nil { //nolint:gosec // test stub must be executable
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "comment.md"), []byte("<!-- flux-diff -->\nFAKE-BODY\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outputFile, summaryFile := filepath.Join(temp, "output"), filepath.Join(temp, "summary")

	// The runner starts steps with `bash --noprofile --norc -e -o pipefail`;
	// running them the same way is what exposes scripts that rely on errexit
	// being off.
	cmd := exec.Command("bash", "--noprofile", "--norc", "-e", "-o", "pipefail", "-c", script)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "RUNNER_TEMP=" + temp,
		"GITHUB_OUTPUT=" + outputFile, "GITHUB_STEP_SUMMARY=" + summaryFile,
	}
	for key, value := range env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	out, err := cmd.Output()

	run := stepRun{stdout: string(out)}
	var exitErr *exec.ExitError
	switch {
	case errors.As(err, &exitErr):
		run.exitCode = exitErr.ExitCode()
		run.stderr = string(exitErr.Stderr)
	case err != nil:
		t.Fatalf("run step %q: %v", name, err)
	}
	output, _ := os.ReadFile(outputFile)
	summary, _ := os.ReadFile(summaryFile)
	run.output, run.summary = string(output), string(summary)

	return run
}

func TestAction_PostCommentFailureDoesNotFailTheJobByDefault(t *testing.T) {
	env := map[string]string{"PR_NUMBER": "3", "IS_FORK": "false", "MAX_SIZE": "65000", "FAIL_ON_ERROR": "false"}

	run := runStep(t, "Post comment", 1, env)
	if run.exitCode != 0 {
		t.Errorf("exit code = %d, want 0 when fail-on-error is false", run.exitCode)
	}
	if !strings.Contains(run.stdout, "::warning::") || !strings.Contains(run.summary, "FAKE-BODY") ||
		!strings.Contains(run.output, "outcome=step-summary") {
		t.Errorf("want a warning, the body in the step summary and the outcome: %+v", run)
	}
}

func TestAction_PostCommentFailureFailsWhenAskedTo(t *testing.T) {
	env := map[string]string{"PR_NUMBER": "3", "IS_FORK": "false", "MAX_SIZE": "65000", "FAIL_ON_ERROR": "true"}

	run := runStep(t, "Post comment", 1, env)
	if run.exitCode == 0 || !strings.Contains(run.summary, "FAKE-BODY") {
		t.Errorf("want a non-zero exit and the body in the step summary: %+v", run)
	}
}

func TestAction_PostCommentSuccessRecordsOutputs(t *testing.T) {
	env := map[string]string{"PR_NUMBER": "3", "IS_FORK": "true", "MAX_SIZE": "65000", "FAIL_ON_ERROR": "true"}

	run := runStep(t, "Post comment", 0, env)
	if run.exitCode != 0 || run.summary != "" {
		t.Errorf("unexpected failure handling on success: %+v", run)
	}
}

func TestAction_ReportResultWarnsByDefaultAndFailsOnRequest(t *testing.T) {
	warn := runStep(t, "Report result", 0, map[string]string{"EXIT_CODE": "1", "FAIL_ON_ERROR": "false"})
	if warn.exitCode != 0 || !strings.Contains(warn.stdout, "::warning::") {
		t.Errorf("default: want exit 0 with a warning: %+v", warn)
	}

	fail := runStep(t, "Report result", 0, map[string]string{"EXIT_CODE": "1", "FAIL_ON_ERROR": "true"})
	if fail.exitCode == 0 || !strings.Contains(fail.stdout, "::error::") {
		t.Errorf("fail-on-error: want a non-zero exit: %+v", fail)
	}
}

func TestAction_ValidateInputsAcceptsPreReleaseTagsOnly(t *testing.T) {
	base := map[string]string{
		"INPUT_FLATE_VERSION": "v0.8.0", "INPUT_MAX_SIZE": "65000", "INPUT_FAIL_ON_ERROR": "false",
		"INPUT_FLATE_TIMEOUT": "10m", "INPUT_CONFIG": ".flux-diff.yaml", "EVENT_NAME": "pull_request",
	}
	cases := map[string]int{
		"v0.1.0": 0, "v0.1.0-rc.1": 0, "v1.2.3-beta": 0,
		"latest": 1, "v1.2": 1, "v1.2.3-": 1, "v1.2.3-rc..1": 1, "v1.2.3-rc/../x": 1, "v1.2.3-rc.1;id": 1, "1.2.3": 1,
	}
	for version, wantExit := range cases {
		env := map[string]string{"INPUT_VERSION": version}
		for key, value := range base {
			env[key] = value
		}
		if got := runStep(t, "Validate inputs", 0, env).exitCode; got != wantExit {
			t.Errorf("version %q: exit %d, want %d", version, got, wantExit)
		}
	}
}

// The report step must stay quiet when the diff step never ran: its exit-code
// output is then empty, which is not a failure to report.
func TestAction_ReportResultRequiresTheDiffStepToHaveRun(t *testing.T) {
	action, _ := loadAction(t)
	for _, step := range action.Runs.Steps {
		if step.Name != "Report result" {
			continue
		}
		const want = "${{ !cancelled() && steps.diff.outputs.exit-code != '' && steps.diff.outputs.exit-code != '0' }}"
		if step.If != want {
			t.Errorf("Report result condition = %q, want %q", step.If, want)
		}

		return
	}
	t.Fatal("no step named Report result")
}

// installFixture lays out release assets and a curl stub that serves them, and
// a gh stub, so the install steps run without network access.
type installFixture struct {
	assets string
	bin    string
	temp   string
}

func newInstallFixture(t *testing.T, version, checksumFor string) installFixture {
	t.Helper()

	root := t.TempDir()
	fixture := installFixture{
		assets: filepath.Join(root, "assets"),
		bin:    filepath.Join(root, "bin"),
		temp:   filepath.Join(root, "runner-temp"),
	}
	for _, dir := range []string{fixture.assets, fixture.bin, fixture.temp} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	asset := "flux-diff_" + strings.TrimPrefix(version, "v") + "_linux_amd64.tar.gz"
	staging := filepath.Join(root, "staging")
	if err := os.MkdirAll(staging, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staging, "flux-diff"), []byte("#!/bin/sh\necho FAKE-FLUX-DIFF\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(fixture.assets, asset)
	if out, err := exec.Command("tar", "-czf", archive, "-C", staging, "flux-diff").CombinedOutput(); err != nil {
		t.Fatalf("tar: %v\n%s", err, out)
	}

	data, err := os.ReadFile(archive) //nolint:gosec // test fixture path
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	hash := hex.EncodeToString(digest[:])
	if checksumFor == "tampered" {
		hash = strings.Repeat("0", 64)
	}
	line := hash + "  " + asset + "\n"
	if checksumFor == "missing" {
		line = hash + "  some-other-asset.tar.gz\n"
	}
	if err := os.WriteFile(filepath.Join(fixture.assets, "checksums.txt"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}

	// The stub copies the asset named by the URL's last path element.
	stub := "#!/bin/sh\nout=\"\"\nwhile [ $# -gt 0 ]; do\n  case \"$1\" in\n    --output) out=\"$2\"; shift ;;\n    http*) url=\"$1\" ;;\n  esac\n  shift\ndone\ncp \"$ASSET_DIR/${url##*/}\" \"$out\"\n"
	if err := os.WriteFile(filepath.Join(fixture.bin, "curl"), []byte(stub), 0o700); err != nil { //nolint:gosec // test stub must be executable
		t.Fatal(err)
	}

	ghStub := "#!/bin/sh\nprintf '%s ' \"$@\" > \"$GH_ARGS_FILE\"\nexit \"${GH_EXIT:-0}\"\n"
	if err := os.WriteFile(filepath.Join(fixture.bin, "gh"), []byte(ghStub), 0o700); err != nil { //nolint:gosec // test stub must be executable
		t.Fatal(err)
	}

	return fixture
}

// installSteps are the steps that bring flux-diff onto the runner, in order.
var installSteps = []string{"Download flux-diff", "Verify flux-diff provenance", "Install flux-diff"}

// run executes the install steps like the runner does: the first failing step
// ends the job. verifyEnv changes the environment of the provenance check only.
func (f installFixture) run(t *testing.T, version string, verifyEnv map[string]string) stepRun {
	t.Helper()

	var run stepRun
	for _, name := range installSteps {
		env := map[string]string{
			"PATH":              f.bin + ":" + os.Getenv("PATH"),
			"ASSET_DIR":         f.assets,
			"RUNNER_TEMP":       f.temp,
			"RUNNER_OS":         "Linux",
			"RUNNER_ARCH":       "X64",
			"ACTION_REPOSITORY": "octo/flux-diff-action",
			"INPUT_VERSION":     version,
		}
		if name == "Verify flux-diff provenance" {
			env["GH_TOKEN"] = "FAKE-DO-NOT-USE"
			env["GH_ARGS_FILE"] = f.ghArgsFile()
			for key, value := range verifyEnv {
				env[key] = value
			}
		}
		run = runStep(t, name, 0, env)
		if run.exitCode != 0 {
			break
		}
	}

	return run
}

func (f installFixture) ghArgsFile() string { return filepath.Join(f.temp, "gh-args") }

func (f installFixture) binaryInstalled() bool {
	_, err := os.Stat(filepath.Join(f.temp, "flux-diff-action", "bin", "flux-diff"))

	return err == nil
}

func TestAction_InstallFluxDiffVerifiesTheChecksumBeforeExtracting(t *testing.T) {
	const version = "v0.1.0-rc.1"

	cases := map[string]struct {
		checksum   string
		wantExit   int
		wantBinary bool
		wantReason string // text that must appear in the output of a failing run
	}{
		"good":     {"good", 0, true, ""},
		"tampered": {"tampered", 1, false, "FAILED"},
		"missing":  {"missing", 1, false, "no checksum for"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fixture := newInstallFixture(t, version, tc.checksum)

			// gh accepts everything here, so only the checksum can reject.
			run := fixture.run(t, version, nil)

			if run.exitCode != tc.wantExit {
				t.Fatalf("exit = %d, want %d\n%s", run.exitCode, tc.wantExit, run.stdout)
			}
			if combined := run.stdout + run.stderr; !strings.Contains(combined, tc.wantReason) {
				t.Errorf("output %q lacks the failure reason %q", combined, tc.wantReason)
			}
			if installed := fixture.binaryInstalled(); installed != tc.wantBinary {
				t.Errorf("binary installed = %v, want %v", installed, tc.wantBinary)
			}
		})
	}
}

func TestAction_InstallFluxDiffRejectsAnArchiveWithoutProvenance(t *testing.T) {
	const version = "v0.1.0-rc.1"

	cases := map[string]struct {
		verifyEnv  map[string]string
		wantReason string
	}{
		"gh rejects the archive": {map[string]string{"GH_EXIT": "1"}, "no valid build provenance"},
		"gh is not installed":    {map[string]string{"PATH": t.TempDir()}, "GitHub CLI (gh) is required"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// The checksum matches, so only the provenance check can reject.
			fixture := newInstallFixture(t, version, "good")

			run := fixture.run(t, version, tc.verifyEnv)

			if run.exitCode == 0 {
				t.Fatal("the install steps succeeded without valid provenance")
			}
			if !strings.Contains(run.stdout, tc.wantReason) {
				t.Errorf("output %q lacks the failure reason %q", run.stdout, tc.wantReason)
			}
			if fixture.binaryInstalled() {
				t.Error("the archive was extracted although its provenance was not verified")
			}
		})
	}
}

// TestAction_ProvenanceCheckWithTheRealGitHubCLI runs the check on the real
// attestation of release v0.3.0 (see testdata/attestation). A wrapper around gh
// adds the stored attestation and trust root, so no network or token is needed;
// the signature and every condition set by action.yml are checked for real.
func TestAction_ProvenanceCheckWithTheRealGitHubCLI(t *testing.T) {
	gh, err := exec.LookPath("gh")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("gh is required in CI")
		}
		t.Skip("gh is not installed")
	}
	fixture, err := filepath.Abs(filepath.Join("testdata", "attestation"))
	if err != nil {
		t.Fatal(err)
	}
	attested, err := os.ReadFile(filepath.Join(fixture, "checksums.txt")) //nolint:gosec // test fixture path
	if err != nil {
		t.Fatal(err)
	}

	const repository, version = "JtheGunner/flux-diff-action", "v0.3.0"
	cases := map[string]struct {
		archive             []byte
		repository, version string
		accepted            bool
	}{
		"release archive":             {attested, repository, version, true},
		"repository in other case":    {attested, strings.ToLower(repository), version, true},
		"archive without attestation": {append([]byte("x"), attested...), repository, version, false},
		"attestation of another tag":  {attested, repository, "v0.2.0", false},
		"attestation of another repo": {attested, "octo/flux-diff-action", version, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			temp, bin := t.TempDir(), t.TempDir()
			dir := filepath.Join(temp, "flux-diff-action")
			if err := os.MkdirAll(dir, 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "flux-diff.tar.gz"), tc.archive, 0o600); err != nil {
				t.Fatal(err)
			}
			wrapper := "#!/bin/sh\nexec \"$REAL_GH\" \"$@\" --bundle \"$FIXTURE/bundle.jsonl\" --custom-trusted-root \"$FIXTURE/trusted-root.jsonl\"\n"
			if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(wrapper), 0o700); err != nil { //nolint:gosec // test stub must be executable
				t.Fatal(err)
			}

			run := runStep(t, "Verify flux-diff provenance", 0, map[string]string{
				"PATH": bin + ":" + os.Getenv("PATH"), "RUNNER_TEMP": temp,
				"HOME":    temp, // gh writes its state below HOME
				"REAL_GH": gh, "FIXTURE": fixture,
				"ACTION_REPOSITORY": tc.repository, "INPUT_VERSION": tc.version,
			})

			if accepted := run.exitCode == 0; accepted != tc.accepted {
				t.Errorf("accepted = %v, want %v\n%s%s", accepted, tc.accepted, run.stdout, run.stderr)
			}
		})
	}
}

// The stored attestation cannot show a self-hosted runner or another workflow,
// so these conditions are checked on the command line.
func TestAction_ProvenanceIsBoundToTheReleaseWorkflowAndTag(t *testing.T) {
	const version = "v0.1.0-rc.1"
	fixture := newInstallFixture(t, version, "good")

	if run := fixture.run(t, version, nil); run.exitCode != 0 {
		t.Fatalf("exit = %d\n%s%s", run.exitCode, run.stdout, run.stderr)
	}

	args, err := os.ReadFile(fixture.ghArgsFile())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"attestation verify ",
		"--hostname github.com ",
		"--repo octo/flux-diff-action ",
		`--cert-identity-regex (?i)^https://github\.com/octo/flux-diff-action/\.github/workflows/release\.yaml@refs/tags/v0\.1\.0-rc\.1$ `,
		"--source-ref refs/tags/" + version + " ",
		"--deny-self-hosted-runners ",
	} {
		if !strings.Contains(string(args), want) {
			t.Errorf("gh arguments %q lack %q", args, want)
		}
	}
	if _, err := os.Stat(filepath.Join(".github", "workflows", "release.yaml")); err != nil {
		t.Errorf("the signer workflow named by action.yml is missing: %v", err)
	}
}

// Nothing may skip the provenance check or run the archive before it.
func TestAction_InstallStepsRunFirstAndUnconditionally(t *testing.T) {
	action, _ := loadAction(t)

	for i, want := range append([]string{"Validate inputs"}, installSteps...) {
		step := action.Runs.Steps[i]
		if step.Name != want {
			t.Fatalf("step %d = %q, want %q", i, step.Name, want)
		}
		if step.If != "" || step.ContinueOnError != "" {
			t.Errorf("step %q must run unconditionally and fail the job", step.Name)
		}
	}
}

// A failing flux-diff must not abort the Render diff step: the step records the
// exit code and succeeds, so that the comment is still posted and the result is
// reported according to fail-on-error.
func TestAction_RenderDiffRecordsAFailingExitCodeAndSucceeds(t *testing.T) {
	run := runStep(t, "Render diff", 1, map[string]string{
		"MANIFEST_PATH": ".", "CONFIG_NAME": ".flux-diff.yaml", "BASE_OVERRIDE": "",
		"MERGE_BASE": strings.Repeat("a", 40), "REGISTRY_CONFIG": "", "MAX_SIZE": "65000", "FLATE_TIMEOUT": "10m",
	})

	if run.exitCode != 0 {
		t.Fatalf("Render diff exit = %d, want 0 even though flux-diff failed\n%s%s", run.exitCode, run.stdout, run.stderr)
	}
	for _, want := range []string{"exit-code=1", "has-comment=true"} {
		if !strings.Contains(run.output, want) {
			t.Errorf("outputs %q lack %q", run.output, want)
		}
	}
}
