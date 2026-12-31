package gitannex

import (
	"os/exec"
	"path"
	"strconv"
	"strings"
)

// extensionLimits are the git-annex settings which decide how much of a file
// name counts as its extension.
type extensionLimits struct {
	maxLength int // annex.maxextensionlength
	maxCount  int // annex.maxextensions
}

var defaultExtensionLimits = extensionLimits{maxLength: 4, maxCount: 2}

// readExtensionLimits reads the limits from the config of the git repo at
// gitDir, using git-annex's defaults for any which aren't set.
func readExtensionLimits(gitDir string) extensionLimits {
	get := func(name string, defaultValue int) int {
		out, err := exec.Command("git", "--git-dir="+gitDir, "config", "--get", name).Output()
		if err != nil {
			return defaultValue
		}
		value, err := strconv.Atoi(strings.TrimSpace(string(out)))
		if err != nil {
			return defaultValue
		}
		return value
	}
	return extensionLimits{
		maxLength: get("annex.maxextensionlength", defaultExtensionLimits.maxLength),
		maxCount:  get("annex.maxextensions", defaultExtensionLimits.maxCount),
	}
}

// extension returns the extension, including the leading dot, which git-annex
// uses in the key of a file called name. It may be empty.
//
// This must match selectExtension in git-annex's Backend/Utilities.hs.
func (l extensionLimits) extension(name string) string {
	parts := strings.Split(strings.TrimLeft(path.Base(name), "."), ".")
	ext := ""
	for i, count := len(parts)-1, 0; i > 0 && count < l.maxCount && len(parts[i]) <= l.maxLength; i-- {
		if strings.ContainsFunc(parts[i], invalidInExtension) {
			continue
		}
		count++
		if parts[i] != "" {
			ext = "." + parts[i] + ext
		}
	}
	return ext
}

// invalidInExtension returns whether r is an ASCII character which git-annex
// doesn't allow in an extension.
func invalidInExtension(r rune) bool {
	return r < 0x80 && !(r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z')
}

// addSuffix returns name with suffix inserted before its extension.
func (l extensionLimits) addSuffix(name, suffix string) string {
	ext := l.extension(name)
	if !strings.HasSuffix(name, ext) {
		// git-annex skipped over a part which isn't valid in an extension.
		ext = ext[strings.LastIndexByte(ext, '.'):]
	}
	stem, found := strings.CutSuffix(name, ext)
	if !found {
		return name + suffix
	}
	return stem + suffix + ext
}
