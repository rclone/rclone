package s3

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAboutStyleFromProvider pins the about=auto provider→style mapping
// and the fail-fast behaviour for unmapped providers.
func TestAboutStyleFromProvider(t *testing.T) {
	for _, tc := range []struct{ provider, wantStyle string }{
		{"RustFS", "rustfs"},
		{"Minio", "minio"},
		{"Ceph", "ceph"},
		{"SeaweedFS", "seaweedfs"},
	} {
		style, err := aboutStyleFromProvider(tc.provider)
		require.NoError(t, err)
		assert.Equal(t, tc.wantStyle, style)
	}
	_, err := aboutStyleFromProvider("AWS")
	require.Error(t, err)
}

// TestAboutOptionValidation pins option validation: empty = disabled,
// explicit styles, unknown value errors.
func TestAboutOptionValidation(t *testing.T) {
	// empty (default) → no error, style ""
	style, err := validateAboutOpt("")
	require.NoError(t, err)
	assert.Equal(t, "", style)
	// "auto" passes through for later provider resolution
	style, err = validateAboutOpt("auto")
	require.NoError(t, err)
	assert.Equal(t, "auto", style)
	// explicit styles OK
	for _, s := range []string{"rustfs", "minio", "ceph", "seaweedfs"} {
		_, err = validateAboutOpt(s)
		require.NoError(t, err)
	}
	// unknown
	_, err = validateAboutOpt("bogus")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bogus")
}

// TestLoadProviderRustFS pins that the new provider YAML loads.
func TestLoadProviderRustFS(t *testing.T) {
	p := loadProvider("RustFS")
	require.NotNil(t, p)
	assert.Equal(t, "RustFS", p.Name)
}
