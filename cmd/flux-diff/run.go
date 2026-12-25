package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/JtheGunner/flux-diff-action/internal/config"
	"github.com/JtheGunner/flux-diff-action/internal/flate"
	"github.com/JtheGunner/flux-diff-action/internal/format"
	"github.com/JtheGunner/flux-diff-action/internal/gitrev"
	"github.com/JtheGunner/flux-diff-action/internal/guard"
	"github.com/JtheGunner/flux-diff-action/internal/model"
	"github.com/JtheGunner/flux-diff-action/internal/sops"
)

// Output formats accepted by --format.
const (
	formatMarkdown = "markdown"
	formatText     = "text"
	formatJSON     = "json"
)

// headWorkingTree is the only --head value that is supported: the checkout at
// --path.
const headWorkingTree = "HEAD"

type runOptions struct {
	base        string
	head        string
	path        string
	strict      bool
	format      string
	config      string
	flateBinary string
	// flateTimeout bounds each flate process; a hung process is killed and
	// reported as a failed run.
	flateTimeout time.Duration
	// registryConfig comes from the trusted command line and may be absolute;
	// it is only passed to flate as a path.
	registryConfig string
	// configBaseRev reads the configuration from this git revision instead of
	// the working tree, so a PR cannot weaken its own checks.
	configBaseRev string
	// repoRoot is the trusted repository root for --config-base-rev and the SOPS checks; it
	// defaults to $GITHUB_WORKSPACE, then to the repository that holds --path.
	repoRoot string
	// configName is the configuration file name looked up with configBaseRev.
	configName string
	// maxSize caps the Markdown body in characters; the format default when 0.
	maxSize int
	// output receives the rendered report instead of stdout.
	output string
	// fullOutput receives the untruncated Markdown, only when maxSize cut it.
	fullOutput string
}

func (o runOptions) validate() error {
	switch o.format {
	case formatMarkdown, formatText, formatJSON:
	default:
		return fmt.Errorf("unsupported --format %q (want markdown, text or json)", o.format)
	}
	if o.head != "" && o.head != headWorkingTree {
		return errors.New("--head other than the working tree is not supported yet: check out the head revision and run with --path")
	}
	if o.configBaseRev != "" && o.config != "" {
		return errors.New("--config and --config-base-rev cannot be combined")
	}
	if o.flateTimeout <= 0 {
		return errors.New("--flate-timeout must be positive")
	}
	if o.fullOutput != "" && o.format != formatMarkdown {
		return errors.New("--full-output needs --format markdown")
	}

	return nil
}

func addRunFlags(cmd *cobra.Command, opts *runOptions) {
	flags := cmd.Flags()
	flags.StringVar(&opts.base, "base", "", "Git revision to compare against (passed to flate --base)")
	flags.StringVar(&opts.head, "head", "", "head revision; only the working tree at --path is supported yet")
	flags.StringVar(&opts.path, "path", ".", "directory holding the Flux manifests")
	flags.BoolVar(&opts.strict, "strict", false, "also exit 1 when units are only partially rendered")
	flags.StringVar(&opts.format, "format", formatMarkdown, "output format: markdown, text or json")
	flags.StringVar(&opts.config, "config", "", "configuration file (default: .flux-diff.yaml in --path, optional; a missing --config file is an error)")
	flags.StringVar(&opts.configBaseRev, "config-base-rev", "", "read the configuration from this git revision (run in --path) instead of the working tree; a missing file means defaults")
	flags.StringVar(&opts.repoRoot, "repo-root", "", "trusted repository root for --config-base-rev and the SOPS checks (default: $GITHUB_WORKSPACE, else the repository holding --path)")
	flags.StringVar(&opts.configName, "config-name", config.FileName, "configuration file name used with --config-base-rev, relative to --path")
	flags.IntVar(&opts.maxSize, "max-size", 0, "maximum Markdown length in characters (default 65000)")
	flags.StringVar(&opts.output, "output", "", "write the report to this file instead of stdout")
	flags.StringVar(&opts.fullOutput, "full-output", "", "with --format markdown, write the untruncated report to this file when --max-size cut the output")
	flags.StringVar(&opts.registryConfig, "registry-config", "", "registry credentials file passed to flate; the only way to supply registry credentials; may be an absolute path")
	flags.StringVar(&opts.flateBinary, "flate-binary", "flate", "flate executable to run")
	flags.DurationVar(&opts.flateTimeout, "flate-timeout", flate.DefaultTimeout, "maximum run time of each flate process; a hung flate is killed and reported as failed")
}

func runDiff(ctx context.Context, opts runOptions, out io.Writer) error {
	if err := opts.validate(); err != nil {
		return err
	}

	cfg, err := loadConfig(opts)
	if err != nil {
		return err
	}

	if opts.registryConfig != "" {
		cfg.RegistryConfig = opts.registryConfig
	}

	// Build the guard first so an invalid maskPatterns glob fails before flate runs.
	masker, err := guard.New(guard.Config{ExtraKeyPatterns: cfg.MaskPatterns})
	if err != nil {
		return fmt.Errorf("set up secret guard: %w", err)
	}

	raw, err := flate.Run(ctx, flate.Options{
		Binary: opts.flateBinary, Path: opts.path, Base: opts.base, Args: cfg.FlateArgs(), Timeout: opts.flateTimeout,
	})
	fromFlate := raw.Warnings
	if errors.Is(err, flate.ErrTimeout) {
		raw = timeoutResult("diff", opts.flateTimeout)
	} else if err != nil {
		return fmt.Errorf("run flate: %w", err)
	} else {
		var manifests []byte
		raw.BrokenInBothSides, manifests, err = buildHead(ctx, opts, cfg, raw)
		if errors.Is(err, flate.ErrTimeout) {
			raw.Failures = append(raw.Failures, timeoutFailure("build", opts.flateTimeout))
		} else if err != nil && !errors.Is(err, flate.ErrStdoutTooLarge) {
			return err
		} else {
			raw.Warnings = append(raw.Warnings, unresolvedWarnings(ctx, opts, cfg, manifests, err)...)
		}
	}

	raw.Warnings = append(raw.Warnings, sopsWarnings(ctx, opts, fromFlate)...)

	// Mask before anything is formatted, written or put into an error.
	masked := masker.MaskResult(raw)
	known := masker.KnownValues(raw)

	if err := writeReport(masked, opts, out); err != nil {
		return err
	}

	if failure := exitError(masked, opts.strict); failure != nil {
		return errors.New(guard.MaskString(failure.Error(), known))
	}

	return nil
}

// buildHead builds the head once more and also returns its manifests: flate's diff stays silent
// for a unit that fails identically in base and head, a build does not. The
// head failures the diff did not report are those units.
func buildHead(ctx context.Context, opts runOptions, cfg config.Config, diff model.Result) ([]model.BrokenUnit, []byte, error) {
	built, manifests, err := flate.Build(ctx, flate.Options{
		Binary: opts.flateBinary, Path: opts.path, Args: cfg.BuildArgs(), Timeout: opts.flateTimeout,
	})
	if err != nil {
		err = fmt.Errorf("run flate build: %w", err)
	}

	return flate.BrokenInBothSides(diff.Failures, built), manifests, err
}

// unresolvedWarnings reports every unit that reads an encrypted object without a
// stand-in in supply. flate renders such a unit with empty or placeholder values
// and says nothing, so its diff would look complete. buildErr says why manifests
// are missing; that only matters in a repository with encrypted files.
func unresolvedWarnings(ctx context.Context, opts runOptions, cfg config.Config, manifests []byte, buildErr error) []model.Warning {
	root, err := repositoryRoot(ctx, opts)
	var references []sops.Reference
	if err == nil && buildErr == nil {
		references, err = sops.UnresolvedReferences(ctx, root, opts.path, manifests, cfg.Supply)
	} else if err == nil {
		var encrypted bool
		if encrypted, err = sops.AnyEncrypted(ctx, root); err == nil && encrypted {
			err = buildErr
		}
	}
	if err != nil {
		return []model.Warning{{
			Code:    model.CodeSOPSUnreadable,
			Message: fmt.Sprintf("units that read SOPS-encrypted objects could not be determined: %v", err),
		}}
	}

	warnings := make([]model.Warning, 0, len(references))
	for _, reference := range references {
		warnings = append(warnings, model.Warning{
			Code: model.CodeSOPSUnreadable, Kind: reference.Kind, Namespace: reference.Namespace, Name: reference.Name,
			Message: fmt.Sprintf("reads the SOPS-encrypted %s, which is never decrypted, so its values are missing in the rendered result; add a stand-in under supply in %s", reference.Source(), config.FileName),
		})
	}

	return warnings
}

// repositoryRoot returns the trusted repository root. --path may hold files of a
// pull request, so a root that the runner knows wins over looking it up there.
func repositoryRoot(ctx context.Context, opts runOptions) (string, error) {
	if opts.repoRoot != "" {
		return opts.repoRoot, nil
	}
	if workspace := os.Getenv("GITHUB_WORKSPACE"); workspace != "" {
		return workspace, nil
	}

	return gitrev.ResolveRoot(ctx, opts.path)
}

// sopsWarnings reports every SOPS-encrypted object that differs between the base
// and the working tree. flate's output never shows them, so without this check
// a pull request that only changes an encrypted Secret would read as "no
// changes". A check that cannot run is reported as well. Objects flate already
// named in reported are left out.
func sopsWarnings(ctx context.Context, opts runOptions, reported []model.Warning) []model.Warning {
	changes, err := changedSOPSObjects(ctx, opts)
	if err != nil {
		return []model.Warning{{
			Code:    model.CodeSOPSUnreadable,
			Message: fmt.Sprintf("changes to SOPS-encrypted files could not be checked: %v", err),
		}}
	}

	type object struct{ kind, namespace, name string }
	named := map[object]bool{}
	for _, warning := range reported {
		if warning.Code == model.CodeSOPSUnreadable {
			named[object{warning.Kind, warning.Namespace, warning.Name}] = true
		}
	}

	var warnings []model.Warning
	for _, change := range changes {
		if named[object{change.Kind, change.Namespace, change.Name}] {
			continue
		}
		warnings = append(warnings, model.Warning{
			Code: model.CodeSOPSUnreadable, Kind: change.Kind, Namespace: change.Namespace, Name: change.Name,
			Message: describeSOPSChange(change),
		})
	}

	return warnings
}

func describeSOPSChange(change sops.Change) string {
	switch {
	case change.Kind == sops.KindSymlink:
		return fmt.Sprintf("symlink %s; it is not followed, so SOPS-encrypted files behind it are not compared", change.Status)
	case change.Status == sops.StatusUnreadable:
		return "the changed file could not be read, so SOPS-encrypted data in it is not compared"
	case change.Status == sops.StatusMoved:
		return "SOPS-encrypted data moved to another file; the content is the same"
	default:
		return fmt.Sprintf("SOPS-encrypted data %s; it is never decrypted, so the difference is not shown", change.Status)
	}
}

// changedSOPSObjects compares with opts.base. Without one flate picks its own
// baseline, which is not known here: that is only an error when the repository
// holds encrypted files at all.
func changedSOPSObjects(ctx context.Context, opts runOptions) ([]sops.Change, error) {
	root, err := repositoryRoot(ctx, opts)
	if err != nil {
		return nil, err
	}

	if opts.base != "" {
		return sops.Changes(ctx, root, opts.base)
	}

	encrypted, err := sops.AnyEncrypted(ctx, root)
	if err != nil {
		return nil, err
	}
	if encrypted {
		return nil, errors.New("no --base given")
	}

	return nil, nil
}

// timeoutResult is the outcome of a run whose flate process was killed after
// the timeout: nothing was rendered, which must never read as "no changes".
func timeoutResult(step string, timeout time.Duration) model.Result {
	return model.Result{Failures: []model.Failure{timeoutFailure(step, timeout)}}
}

// timeoutFailure names the flate step that timed out. Its text is built here,
// never from flate output, so it carries nothing that needs masking.
func timeoutFailure(step string, timeout time.Duration) model.Failure {
	return model.Failure{
		Kind:   "flate",
		Name:   step,
		Reason: fmt.Sprintf("timed out after %s; the result is incomplete. Re-run the job or raise the flate timeout", timeout),
	}
}

// loadConfig reads the explicit --config file (which must exist) or, without
// one, the optional .flux-diff.yaml in --path. Relative paths inside the file
// resolve against the directory of the file.
func loadConfig(opts runOptions) (config.Config, error) {
	if opts.config != "" {
		cfg, err := config.LoadRequired(opts.config)
		if err != nil {
			return config.Config{}, fmt.Errorf("load --config: %w", err)
		}

		return cfg, nil
	}

	if opts.configBaseRev != "" {
		return loadBaseConfig(opts)
	}

	cfg, err := config.Load(filepath.Join(opts.path, config.FileName))
	if err != nil {
		return config.Config{}, fmt.Errorf("load %s: %w", config.FileName, err)
	}

	return cfg, nil
}

// loadBaseConfig reads the configuration as stored in opts.configBaseRev. A PR
// controls the file in its head, so the base version is the trusted one. A
// missing file means defaults; symlinks are rejected.
func loadBaseConfig(opts runOptions) (config.Config, error) {
	ctx := context.Background()
	root, err := repositoryRoot(ctx, opts)
	if err != nil {
		return config.Config{}, fmt.Errorf("load %s from --config-base-rev: %w", opts.configName, err)
	}

	data, err := gitrev.ReadFile(ctx, root, opts.path, opts.configBaseRev, opts.configName)
	if errors.Is(err, gitrev.ErrNotFound) {
		return config.Config{}, nil
	}
	if err != nil {
		return config.Config{}, fmt.Errorf("load %s from --config-base-rev: %w", opts.configName, err)
	}

	cfg, err := config.Parse(data, opts.path)
	if err != nil {
		return config.Config{}, fmt.Errorf("load %s from --config-base-rev: %w", opts.configName, err)
	}

	return cfg, nil
}

// writeReport renders the masked result to opts.output or out. It also writes
// the untruncated Markdown to opts.fullOutput when the report was cut.
func writeReport(masked model.Result, opts runOptions, out io.Writer) error {
	rendered, truncated, err := render(masked, opts.format, opts.maxSize)
	if err != nil {
		return err
	}

	if opts.output == "" {
		if _, err := io.WriteString(out, rendered); err != nil {
			return fmt.Errorf("write output: %w", err)
		}
	} else if err := os.WriteFile(opts.output, []byte(rendered), 0o600); err != nil {
		return fmt.Errorf("write --output file: %w", err)
	}

	if truncated && opts.fullOutput != "" {
		full, _ := format.Markdown(masked, format.MarkdownOptions{MaxChars: math.MaxInt32})
		if err := os.WriteFile(opts.fullOutput, []byte(full), 0o600); err != nil {
			return fmt.Errorf("write --full-output file: %w", err)
		}
	}

	return nil
}

func render(masked model.Result, outputFormat string, maxSize int) (rendered string, truncated bool, err error) {
	switch outputFormat {
	case formatText:
		return format.Text(masked), false, nil
	case formatJSON:
		rendered, err = format.JSON(masked)

		return rendered, false, err
	default:
		rendered, truncated = format.Markdown(masked, format.MarkdownOptions{MaxChars: maxSize})

		return rendered, truncated, nil
	}
}

// exitError maps a masked result to the process outcome: nil for a completed
// run, an error (exit code 1) when a unit failed, and with strict also when a
// unit is only partial.
func exitError(masked model.Result, strict bool) error {
	if len(masked.Failures) > 0 || masked.ExitCode != 0 {
		return errors.New(format.FailureSummary(masked))
	}
	if strict && format.IsPartial(masked) {
		return errors.New(format.PartialSummary(masked))
	}

	return nil
}
