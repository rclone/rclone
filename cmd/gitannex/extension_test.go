package gitannex

import (
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// extensionTests have what git-annex uses as the extension of each name, which
// TestEndToEndImport checks against git-annex itself.
var extensionTests = []struct {
	name     string
	ext      string
	suffixed string
}{
	{"noext", "", "noext_X"},
	{".hidden", "", ".hidden_X"},
	{".hidden.txt", ".txt", ".hidden_X.txt"},
	{".ab.gz", ".gz", ".ab_X.gz"},
	{"a.txt", ".txt", "a_X.txt"},
	{"dir.d/noext", "", "dir.d/noext_X"},
	{"a.tar.gz", ".tar.gz", "a_X.tar.gz"},
	{"a.b.tar.gz", ".tar.gz", "a.b_X.tar.gz"},
	{"v1.2 report.final.docx", ".docx", "v1.2 report.final_X.docx"},
	{"data.backup.jsonld", "", "data.backup.jsonld_X"},
	{"behavior .pptx", ".pptx", "behavior _X.pptx"},
	{"x.ab.c d.gz", ".ab.gz", "x.ab.c d_X.gz"},
	{"x.gz.c d", ".gz", "x.gz.c d_X"},
	{"a..gz", ".gz", "a._X.gz"},
	{"a.é", ".é", "a_X.é"},
	{"a.", "", "a._X"},
}

func TestExtension(t *testing.T) {
	for _, test := range extensionTests {
		assert.Equal(t, test.ext, defaultExtensionLimits.extension(test.name), test.name)
		assert.Equal(t, test.suffixed, defaultExtensionLimits.addSuffix(test.name, "_X"), test.name)
	}
	assert.Equal(t, ".jsonld", extensionLimits{maxLength: 6, maxCount: 1}.extension("data.backup.jsonld"))
	assert.Equal(t, ".backup.jsonld", extensionLimits{maxLength: 6, maxCount: 2}.extension("data.backup.jsonld"))
	assert.Equal(t, "", extensionLimits{}.extension("a.txt"))
}

func TestReadExtensionLimits(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	require.NoError(t, exec.Command("git", "init", "--bare", dir).Run())
	assert.Equal(t, defaultExtensionLimits, readExtensionLimits(dir))

	require.NoError(t, exec.Command("git", "--git-dir", dir, "config", "annex.maxextensionlength", "6").Run())
	assert.Equal(t, extensionLimits{maxLength: 6, maxCount: 2}, readExtensionLimits(dir))
}
