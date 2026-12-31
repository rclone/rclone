package bisync

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/cmd/bisync/bilib"
	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/unicode/norm"
)

// newTestAliasRun makes a minimal bisyncRun backed by two local paths
func newTestAliasRun(t *testing.T, listing1, listing2 string) *bisyncRun {
	t.Helper()
	ctx := context.Background()
	f1, err := fs.NewFs(ctx, t.TempDir())
	require.NoError(t, err)
	f2, err := fs.NewFs(ctx, t.TempDir())
	require.NoError(t, err)
	return &bisyncRun{
		fs1:      f1,
		fs2:      f2,
		aliases:  bilib.AliasMap{},
		opt:      &Options{},
		listing1: listing1,
		listing2: listing2,
	}
}

func writeTestListing(t *testing.T, name, file string) {
	t.Helper()
	ls := newFileList()
	ls.put(file, 5, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), "", "-", "-")
	require.NoError(t, ls.save(name))
}

// TestCheckSyncWithAliasesUnicode verifies that validating listings created
// before march runs accepts names that differ only in unicode normalization.
func TestCheckSyncWithAliasesUnicode(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	nfc := norm.NFC.String("caf\u00e9.txt")
	nfd := norm.NFD.String("caf\u00e9.txt")
	require.NotEqual(t, nfc, nfd)

	listing1 := filepath.Join(dir, "alias.path1.lst-old")
	listing2 := filepath.Join(dir, "alias.path2.lst-old")
	writeTestListing(t, listing1, nfc)
	writeTestListing(t, listing2, nfd)
	b := newTestAliasRun(t, listing1, listing2)

	// without aliases the listings do not match
	require.Error(t, b.checkSync(listing1, listing2))

	// building the aliases from the listings makes them match
	b.aliases = bilib.AliasMap{}
	require.NoError(t, b.checkSyncWithAliases(ctx, listing1, listing2))
	assert.Equal(t, nfd, b.aliases.Alias(nfc))
	assert.Equal(t, nfc, b.aliases.Alias(nfd))
}

// TestCheckSyncWithAliasesMismatch verifies a real content difference still fails
func TestCheckSyncWithAliasesMismatch(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	nfc := norm.NFC.String("caf\u00e9.txt")
	nfd := norm.NFD.String("caf\u00e9.txt")
	listing1 := filepath.Join(dir, "alias.path1.lst-old")
	listing2 := filepath.Join(dir, "alias.path2.lst-old")
	writeTestListing(t, listing1, nfc)
	writeTestListing(t, listing2, nfd)
	writeTestListing(t, listing2, "other.txt")
	b := newTestAliasRun(t, listing1, listing2)
	require.Error(t, b.checkSyncWithAliases(ctx, listing1, listing2))
}

// TestAddListingAliasesAmbiguous verifies ambiguous normalization groups are
// left unaliased rather than picking an arbitrary match.
func TestAddListingAliasesAmbiguous(t *testing.T) {
	ctx := context.Background()
	ls1, ls2 := newFileList(), newFileList()
	nfc := norm.NFC.String("caf\u00e9.txt")
	nfd := norm.NFD.String("caf\u00e9.txt")
	ls1.put(nfc, 1, time.Time{}, "", "-", "-")
	ls1.put(nfd, 1, time.Time{}, "", "-", "-")
	ls2.put(nfd, 1, time.Time{}, "", "-", "-")
	b := newTestAliasRun(t, "", "")
	b.addListingAliases(ctx, ls1, ls2)
	assert.Equal(t, bilib.AliasMap{}, b.aliases)
}
