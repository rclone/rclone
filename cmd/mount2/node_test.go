//go:build linux || (darwin && amd64)

package mount2

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscommon"
)

// TestDirStreamSeekdir checks that Seekdir repositions the snapshot directory
// stream to an arbitrary offset. A kernel-NFS-exported mount needs this for
// readdir continuation: the stateless server opens a fresh handle and seeks to
// the last returned cookie on every batch. Offset 0 must still reset to the
// start (the rewind / re-read case) and offsets at or past the end must clamp
// to EOF.
func TestDirStreamSeekdir(t *testing.T) {
	ctx := context.Background()
	// 3 real entries plus the synthesized "." and ".." => 5 entries total,
	// occupying internal indices 0..4 (go-fuse offsets 1..5). HasNext is true
	// while i < len(nodes)+2, i.e. i < 5.
	ds := &dirStream{nodes: make(vfs.Nodes, 3)}

	for _, tc := range []struct {
		off      uint64
		wantI    int
		wantNext bool
	}{
		{2, 2, true},    // resume at the first real entry
		{4, 4, true},    // last entry
		{5, 5, false},   // exactly at end => EOF
		{99, 99, false}, // past end => clamped to EOF via HasNext
	} {
		if errno := ds.Seekdir(ctx, tc.off); errno != 0 {
			t.Fatalf("Seekdir(%d) returned errno %v, want 0", tc.off, errno)
		}
		if ds.i != tc.wantI {
			t.Errorf("Seekdir(%d): i = %d, want %d", tc.off, ds.i, tc.wantI)
		}
		if got := ds.HasNext(); got != tc.wantNext {
			t.Errorf("Seekdir(%d): HasNext() = %v, want %v", tc.off, got, tc.wantNext)
		}
	}
}

func TestDirStreamExternalChanges(t *testing.T) {
	ctx := t.Context()
	origin := t.TempDir()
	f, err := local.NewFs(ctx, "local", origin, configmap.Simple{})
	if err != nil {
		t.Fatal(err)
	}
	opt := vfscommon.Opt
	opt.DirCacheTime = fs.Duration(time.Hour)
	v := vfs.New(ctx, f, &opt)
	t.Cleanup(v.Shutdown)
	root, err := v.Root()
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(origin, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("a")
	write("b")
	stream, errno := (&Node{node: root}).Readdir(ctx)
	if errno != 0 {
		t.Fatal(errno)
	}
	defer stream.Close()
	ds := stream.(*dirStream)
	check := func(want ...string) {
		t.Helper()
		var names []string
		for ds.HasNext() {
			ent, errno := ds.Next()
			if errno != 0 {
				t.Fatal(errno)
			}
			names = append(names, ent.Name)
		}
		if !slices.Equal(names, want) {
			t.Fatalf("directory entries = %v, want %v", names, want)
		}
	}
	check(".", "..", "a", "b")
	if err := os.Rename(filepath.Join(origin, "a"), filepath.Join(origin, "c")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(origin, "b")); err != nil {
		t.Fatal(err)
	}
	write("d")
	if errno := ds.Seekdir(ctx, 3); errno != 0 {
		t.Fatal(errno)
	}
	check("b")
	if errno := ds.Seekdir(ctx, 0); errno != 0 {
		t.Fatal(errno)
	}
	check(".", "..", "a", "b")
	root.ForgetAll()
	if errno := ds.Seekdir(ctx, 0); errno != 0 {
		t.Fatal(errno)
	}
	check(".", "..", "c", "d")
}
