package toolchain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
)

const (
	// ImageRegistry is the registry namespace toolchain images are pushed to.
	ImageRegistry = "docker.io/slimslenderslacks"
	// BuilderSchemaVersion is bumped when the way images are built changes in
	// a way that should invalidate every cached image.
	BuilderSchemaVersion = "1"

	repoPrefix = "toolchain-"
	tagLen     = 12 // hex characters of the sha256 used as the tag
)

var harnessRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// ImageRepo is the repository (without tag) for a harness's toolchain images.
func ImageRepo(harness string) (string, error) {
	if !harnessRe.MatchString(harness) {
		return "", fmt.Errorf("toolchain: invalid harness name %q: want lowercase letters, digits, '.', '_' and '-'", harness)
	}
	return ImageRegistry + "/" + repoPrefix + harness, nil
}

// ImageTag is the deterministic tag for an image built from the merged spec
// for harness on top of acp-kit acpKitVersion. It changes only when the
// package set, the nixpkgs pin, the harness, the acp-kit version or
// BuilderSchemaVersion changes; package order and duplicates do not matter.
func ImageTag(harness string, merged Spec, acpKitVersion string) string {
	h := sha256.New()
	// Length-prefix each field so values cannot run into one another.
	field := func(s string) {
		h.Write([]byte(strconv.Itoa(len(s)) + ":" + s + "\n"))
	}
	field(BuilderSchemaVersion)
	field(harness)
	field(acpKitVersion)
	field(merged.Digest()) // covers the sorted packages and the nixpkgs pin
	return hex.EncodeToString(h.Sum(nil))[:tagLen]
}

// ImageKey returns the full image reference, e.g.
// docker.io/slimslenderslacks/toolchain-claude-code:0123456789ab.
func ImageKey(harness string, merged Spec, acpKitVersion string) (string, error) {
	repo, err := ImageRepo(harness)
	if err != nil {
		return "", err
	}
	if err := merged.Validate(); err != nil {
		return "", err
	}
	return repo + ":" + ImageTag(harness, merged, acpKitVersion), nil
}
