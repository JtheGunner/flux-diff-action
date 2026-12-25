package flate

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
)

// PinnedVersion is the flate release this project is tested against. CI and
// the Action download exactly this version.
//
// v0.8.1 to v0.8.3 are not usable: "flate build" fails there with "not found"
// for Kustomizations that exist and that "flate diff" renders, so they would be
// reported as already broken in base and head on every run.
const PinnedVersion = "v0.8.0"

// MinVersion is the oldest flate release whose JSON and stderr formats are
// supported. Older releases can hang on a SOPS-encrypted Secret that is also
// supplied (testdata/repro/flate-sops-supply-hang).
const MinVersion = "v0.8.0"

var versionPattern = regexp.MustCompile(`v?(\d+)\.(\d+)\.(\d+)`)

var errUnparseableVersion = errors.New("unparseable version")

type semver [3]int

func parseVersion(text string) (semver, error) {
	match := versionPattern.FindStringSubmatch(text)
	if match == nil {
		return semver{}, errUnparseableVersion
	}

	var version semver
	for i := range version {
		number, err := strconv.Atoi(match[i+1])
		if err != nil {
			return semver{}, errUnparseableVersion
		}
		version[i] = number
	}

	return version, nil
}

// compareVersions returns -1, 0 or 1 when a is older than, equal to or newer
// than b. Pre-release and build suffixes are ignored.
func compareVersions(a, b string) (int, error) {
	left, err := parseVersion(a)
	if err != nil {
		return 0, fmt.Errorf("compare %q: %w", a, err)
	}

	right, err := parseVersion(b)
	if err != nil {
		return 0, fmt.Errorf("compare %q: %w", b, err)
	}

	for i := range left {
		switch {
		case left[i] < right[i]:
			return -1, nil
		case left[i] > right[i]:
			return 1, nil
		}
	}

	return 0, nil
}
