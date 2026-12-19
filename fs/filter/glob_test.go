package filter

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGlobToDirGlobs(t *testing.T) {
	for _, test := range []struct {
		in   string
		want []string
	}{
		{`*`, []string{"/**"}},
		{`/*`, []string{"/"}},
		{`*.jpg`, []string{"/**"}},
		{`/*.jpg`, []string{"/"}},
		{`//*.jpg`, []string{"/"}},
		{`///*.jpg`, []string{"/"}},
		{`/a/*.jpg`, []string{"/a/", "/"}},
		{`/a//*.jpg`, []string{"/a/", "/"}},
		{`/a///*.jpg`, []string{"/a/", "/"}},
		{`/a/b/*.jpg`, []string{"/a/b/", "/a/", "/"}},
		{`a/*.jpg`, []string{"a/"}},
		{`a/b/*.jpg`, []string{"a/b/", "a/"}},
		{`*/*/*.jpg`, []string{"*/*/", "*/"}},
		{`a/b/`, []string{"a/b/", "a/"}},
		{`a/b`, []string{"a/"}},
		{`a/b/*.{jpg,png,gif}`, []string{"a/b/", "a/"}},
		{`/a/{jpg,png,gif}/*.{jpg,png,gif}`, []string{"/a/{jpg,png,gif}/", "/a/", "/"}},
		{`a/{b,{c,d}}/*.jpg`, []string{"/**"}},
		{`a/{b\/c,d}/e`, []string{"/**"}},
		{`a/{[b/c],d}/e`, []string{"/**"}},
		{`a/{a,a*b,a**c}/d/`, []string{"a/a/d/", "a/a/", "a/", "a/a*b/d/", "a/a*b/", "a/a**c/d/", "a/a**c/", "a/a**/"}},
		{`/a/{a,a*b,a/c,d}/d/`, []string{"/a/a/d/", "/a/a/", "/a/", "/", "/a/a*b/d/", "/a/a*b/", "/a/a/c/d/", "/a/a/c/", "/a/d/d/", "/a/d/"}},
		{`/ssh/{config,vault/keys/**}`, []string{"/ssh/", "/", "/ssh/vault/keys/**/", "/ssh/vault/keys/", "/ssh/vault/"}},
		{`/a/{{.*}}/d/`, []string{"/**"}},
		{`**`, []string{"**/"}},
		{`a**`, []string{"a**/"}},
		{`a**b`, []string{"a**/"}},
		{`a**b**c**d`, []string{"a**b**c**/", "a**b**/", "a**/"}},
		{`a**b/c**d`, []string{"a**b/c**/", "a**b/", "a**/"}},
		{`/A/a**b/B/c**d/C/`, []string{"/A/a**b/B/c**d/C/", "/A/a**b/B/c**d/", "/A/a**b/B/c**/", "/A/a**b/B/", "/A/a**b/", "/A/a**/", "/A/", "/"}},
		{`/var/spool/**/ncw`, []string{"/var/spool/**/", "/var/spool/", "/var/", "/"}},
		{`var/spool/**/ncw/`, []string{"var/spool/**/ncw/", "var/spool/**/", "var/spool/", "var/"}},
		{"/file1.jpg", []string{`/`}},
		{"/file2.png", []string{`/`}},
		{"/*.jpg", []string{`/`}},
		{"/*.png", []string{`/`}},
		{"/potato", []string{`/`}},
		{"/sausage1", []string{`/`}},
		{"/sausage2*", []string{`/`}},
		{"/sausage3**", []string{`/sausage3**/`, "/"}},
		{"/a/*.jpg", []string{`/a/`, "/"}},
	} {
		_, err := GlobPathToRegexp(test.in, false)
		assert.NoError(t, err)
		got := globToDirGlobs(test.in)
		assert.Equal(t, test.want, got, test.in)
	}
}

func TestGlobToDirGlobsExpansionLimit(t *testing.T) {
	// 6 path brace groups expand to exactly maxPathBraceGlobs globs
	glob := strings.Repeat(`{a,b/}`, 6) + `c`
	assert.Len(t, expandPathBraceGlobs(glob), maxPathBraceGlobs)
	assert.NotEqual(t, []string{"/**"}, globToDirGlobs(glob))

	// Any more and we fall back to looking in all directories
	for _, n := range []int{7, 20, 100} {
		glob := strings.Repeat(`{a,b/}`, n) + `c`
		assert.Nil(t, expandPathBraceGlobs(glob), n)
		assert.Equal(t, []string{"/**"}, globToDirGlobs(glob), n)
	}
}
