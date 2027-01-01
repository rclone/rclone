// rsync style glob parser

package filter

import (
	"regexp"
	"strings"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/glob"
)

// GlobPathToRegexp converts an rsync style glob path to a regexp
func GlobPathToRegexp(pattern string, ignoreCase bool) (*regexp.Regexp, error) {
	return glob.PathToRegexp(pattern, ignoreCase)
}

// GlobStringToRegexp converts an rsync style glob string to a regexp
//
// See glob.StringToRegexp for the meaning of addAnchors and ignoreCase.
func GlobStringToRegexp(pattern string, addAnchors bool, ignoreCase bool) (*regexp.Regexp, error) {
	return glob.StringToRegexp(pattern, addAnchors, ignoreCase)
}

var (
	// Can't deal with
	//   / or ** in {}
	//   {{ regexp }}
	//   nested {} (the inner braces are opaque to the directory split below)
	tooHardRe = regexp.MustCompile(`({[^{}]*(\*\*|/)[^{}]*})|\{\{|\}\}|\{[^{}]*\{`)

	// Squash all /
	squashSlash = regexp.MustCompile(`/{2,}`)
)

// globToDirGlobs takes a file glob and turns it into a series of
// directory globs.  When matched with a directory (with a trailing /)
// this should answer the question as to whether this glob could be in
// this directory.
func globToDirGlobs(glob string) (out []string) {
	if tooHardRe.MatchString(glob) {
		// Can't figure this one out so return any directory might match
		fs.Infof(nil, "Can't figure out directory filters from %q: looking in all directories", glob)
		out = append(out, "/**")
		return out
	}

	// Get rid of multiple /s
	glob = squashSlash.ReplaceAllString(glob, "/")

	// An unrooted glob that can match across directories (contains "/" or
	// "**") may match at any depth, so any directory could be an ancestor
	// of a match and none may be pruned. Globs starting with "**" already
	// include "**/" in their list which matches every directory.
	if !strings.HasPrefix(glob, "/") && !strings.HasPrefix(glob, "**") &&
		(strings.Contains(glob, "/") || strings.Contains(glob, "**")) {
		out = append(out, "/**")
		return out
	}

	// Split on / or **
	// (** can contain /)
	for {
		i := strings.LastIndex(glob, "/")
		j := strings.LastIndex(glob, "**")
		what := ""
		if j > i {
			i = j
			what = "**"
		}
		if i < 0 {
			if len(out) == 0 {
				out = append(out, "/**")
			}
			break
		}
		glob = glob[:i]
		newGlob := glob + what + "/"
		if len(out) == 0 || out[len(out)-1] != newGlob {
			out = append(out, newGlob)
		}
	}

	return out
}
