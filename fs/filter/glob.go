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
	//   {{ regexp }}
	//   nested {} (the inner braces are opaque to the directory split below)
	tooHardRe = regexp.MustCompile(`\{\{|\}\}|\{[^{}]*\{`)

	// Squash all /
	squashSlash = regexp.MustCompile(`/{2,}`)
)

// maxPathBraceGlobs limits how many globs expandPathBraceGlobs may
// produce. Each brace group with a path alternative multiplies the
// count, so above this we look in all directories instead.
const maxPathBraceGlobs = 64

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

	globs := expandPathBraceGlobs(glob)
	if globs == nil {
		fs.Infof(nil, "Can't figure out directory filters from %q: looking in all directories", glob)
		return []string{"/**"}
	}
	seen := make(map[string]struct{})
	for _, glob := range globs {
		for _, dirGlob := range globToDirGlobsSingle(glob) {
			if _, ok := seen[dirGlob]; ok {
				continue
			}
			seen[dirGlob] = struct{}{}
			out = append(out, dirGlob)
		}
	}
	return out
}

// expandPathBraceGlobs expands brace groups containing path separators or
// recursive wildcards, leaving ordinary filename alternatives untouched.
//
// It returns nil if the glob can't be expanded or would expand to more
// than maxPathBraceGlobs globs.
func expandPathBraceGlobs(glob string) []string {
	for start := 0; start < len(glob); start++ {
		switch glob[start] {
		case '\\':
			start++
			continue
		case '[':
			start = skipGlobClass(glob, start)
			continue
		case '{':
		default:
			continue
		}

		end := start + 1
		for end < len(glob) && glob[end] != '}' {
			if glob[end] == '\\' {
				end++
			} else if glob[end] == '[' {
				end = skipGlobClass(glob, end)
			}
			end++
		}
		if end == len(glob) {
			return []string{glob}
		}

		content := glob[start+1 : end]
		if braceContainsOpaquePathPattern(content) {
			return nil
		}
		if !braceContainsPathPattern(content) {
			start = end
			continue
		}

		var expanded []string
		for _, option := range splitBraceOptions(content) {
			suffixExpansions := expandPathBraceGlobs(glob[:start] + option + glob[end+1:])
			if suffixExpansions == nil {
				return nil
			}
			expanded = append(expanded, suffixExpansions...)
			if len(expanded) > maxPathBraceGlobs {
				return nil
			}
		}
		return expanded
	}
	return []string{glob}
}

// braceContainsOpaquePathPattern reports whether a brace group hides a / or
// ** inside a character class or behind an escape.
func braceContainsOpaquePathPattern(content string) bool {
	for i := 0; i < len(content); i++ {
		switch content[i] {
		case '\\':
			if i+1 < len(content) && (content[i+1] == '/' ||
				(content[i+1] == '*' && i+2 < len(content) && content[i+2] == '*')) {
				return true
			}
			i++
		case '[':
			end := skipGlobClass(content, i)
			class := content[i : end+1]
			if strings.Contains(class, "/") || strings.Contains(class, "**") {
				return true
			}
			i = end
		}
	}
	return false
}

// braceContainsPathPattern reports whether a brace group contains a / or **.
func braceContainsPathPattern(content string) bool {
	for i := 0; i < len(content); i++ {
		switch content[i] {
		case '\\':
			i++
		case '[':
			i = skipGlobClass(content, i)
		case '/':
			return true
		case '*':
			if i+1 < len(content) && content[i+1] == '*' {
				return true
			}
		}
	}
	return false
}

// splitBraceOptions splits the contents of a brace group on unescaped commas.
func splitBraceOptions(content string) []string {
	var options []string
	start := 0
	for i := 0; i < len(content); i++ {
		switch content[i] {
		case '\\':
			i++
		case '[':
			i = skipGlobClass(content, i)
		case ',':
			options = append(options, content[start:i])
			start = i + 1
		}
	}
	return append(options, content[start:])
}

// skipGlobClass returns the index of the ] closing the class starting at start.
func skipGlobClass(glob string, start int) int {
	for i := start + 1; i < len(glob); i++ {
		if glob[i] == '\\' {
			i++
			continue
		}
		if glob[i] == ']' {
			return i
		}
	}
	return len(glob) - 1
}

// globToDirGlobsSingle turns a glob without path brace groups into directory globs.
func globToDirGlobsSingle(glob string) (out []string) {

	// Get rid of multiple /s
	glob = squashSlash.ReplaceAllString(glob, "/")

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
