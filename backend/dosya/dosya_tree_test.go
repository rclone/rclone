package dosya

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/dosya/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fs/walk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const treeRoute = "GET /api/sync/tree"

// describe returns all that is known of each of the entries
func describe(entries fs.DirEntries) []string {
	out := []string{}
	for _, entry := range entries {
		if o, ok := entry.(*Object); ok {
			ctx := context.Background()
			out = append(out, fmt.Sprintln(o.Remote(), o.ID(), o.Size(), o.ModTime(ctx).Unix(), o.file.ContentHash, o.MimeType(ctx)))
		} else {
			out = append(out, fmt.Sprintln(entry.Remote()+"/", entry.(fs.Directory).ID()))
		}
	}
	sort.Strings(out)
	return out
}

// walkAll lists f folder by folder, as sync does
func walkAll(t *testing.T, f *Fs) []string {
	var all fs.DirEntries
	require.NoError(t, walk.Walk(context.Background(), f, "", true, -1, func(_ string, entries fs.DirEntries, err error) error {
		all = append(all, entries...)
		return err
	}))
	return describe(all)
}

// listAll lists f as sync --fast-list does
func listAll(f *Fs, dir string) ([]string, error) {
	var all fs.DirEntries
	err := f.ListR(context.Background(), dir, func(entries fs.DirEntries) error {
		all = append(all, entries...)
		return nil
	})
	return describe(all), err
}

// upload describes a file to upload
func upload(remote, content string) fs.ObjectInfo {
	return object.NewStaticObjectInfo(remote, time.Unix(1650000000, 0), int64(len(content)), true, nil, nil)
}

func TestNewFs(t *testing.T) {
	ctx := context.Background()
	s := newFakeServer(t)
	s.write("a/b/c/file", "1")
	s.write("file", "2")
	for _, test := range []struct {
		root, wantRoot string
		wantErr        error
	}{
		{"a/b/c", "a/b/c", nil},
		{"a/b/c/file", "a/b/c", fs.ErrorIsFile},
		{"file", "", fs.ErrorIsFile},
		{"a/x/y", "a/x/y", nil},
	} {
		t.Run(test.root, func(t *testing.T) {
			f, err := s.newFs(test.root)
			assert.Equal(t, test.wantErr, err)
			assert.Equal(t, test.wantRoot, f.Root())
			if test.root == "a/x/y" {
				_, err = f.List(ctx, "")
				assert.ErrorIs(t, err, fs.ErrorDirNotFound)
				assert.Len(t, s.requests(), 2)
			} else {
				_, err = f.NewObject(ctx, "file")
				assert.NoError(t, err)
				assert.Len(t, s.requests(), 1)
			}
		})
	}
}

// What wasn't there for NewFs may have been made by something else since
func TestNewFsBeforeRootIsMade(t *testing.T) {
	ctx := context.Background()
	for _, root := range []string{"dst", "a/b/dst"} {
		t.Run(root, func(t *testing.T) {
			s := newFakeServer(t)
			s.mkdir("a")
			list, err := s.newFs(root)
			require.NoError(t, err)
			find, err := s.newFs(root)
			require.NoError(t, err)
			s.write(root+"/file", "x")
			entries, err := list.List(ctx, "")
			require.NoError(t, err)
			assert.Len(t, entries, 1)
			_, err = find.NewObject(ctx, "file")
			assert.NoError(t, err)
		})
	}
}

func TestNewObject(t *testing.T) {
	s := newFakeServer(t)
	s.write("one/two/three/file", "x")
	s.mkdir("one/folder")
	s.write(`one/"two"/it's`, "x") // made by a client which doesn't replace these
	s.write("one/＂three＂/isn＇t", "x")
	for _, test := range []struct {
		remote string
		want   bool
		most   int // requests
	}{
		{"one/two/three/file", true, 1},
		{"one/two/three/missing", false, 1},
		{"one/missing/file", false, 1},
		{"one/folder", false, 2},
		{`one/"two"/it's`, true, 5},
		{`one/"three"/isn't`, true, 5},
		{`one/"two"/isn't`, false, 5},
	} {
		t.Run(test.remote, func(t *testing.T) {
			f := s.mustFs("")
			o, err := f.NewObject(context.Background(), test.remote)
			if test.want {
				require.NoError(t, err)
				assert.Equal(t, test.remote, o.Remote())
			} else {
				assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
			}
			assert.LessOrEqual(t, len(s.requests()), test.most)
		})
	}
}

func TestListEverything(t *testing.T) {
	for _, test := range []struct {
		name        string
		change      func(s *fakeServer)
		walk, listR int // most requests that takes
	}{
		{"OneTree", func(s *fakeServer) {}, 5, 1},
		{"TooManyFiles", func(s *fakeServer) { s.maxFiles = 20 }, 25, 20},
		{"TooManyInAFolder", func(s *fakeServer) { s.maxFiles = 2 }, 150, 100},
		{"NoTrees", func(s *fakeServer) { s.noTree = true }, 80, 80},
		{"NotAllowed", func(s *fakeServer) { // for this API key
			s.hook("GET /api/sync/tree", func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
				w.WriteHeader(http.StatusForbidden)
			})
		}, 80, 80},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newFakeServer(t)
			for i := range 10 {
				s.mkdir(fmt.Sprintf("root/%d/empty", i))
				for j := range 3 {
					s.write(fmt.Sprintf("root/%d/file%d.txt", i, j), "x")
					s.write(fmt.Sprintf("root/%d/a/b%d/file", i, j), "content")
				}
			}
			s.write(`root/"0"/it's`, "x")
			test.change(s)
			want := s.entries("root")
			for i := range want { // as rclone sees them
				want[i] = strings.NewReplacer("＂", `"`, "＇", "'").Replace(want[i])
			}
			f := s.mustFs("root")
			assert.Equal(t, want, walkAll(t, f))
			assert.LessOrEqual(t, len(s.requests()), test.walk)
			got, err := listAll(f, "")
			require.NoError(t, err)
			assert.Equal(t, want, got)
			assert.LessOrEqual(t, len(s.requests()), test.listR)
		})
	}
}

func TestListAgain(t *testing.T) {
	ctx := context.Background()
	s := newFakeServer(t)
	s.write("dir/sub/file", "x")
	f := s.mustFs("")
	list := func(dir string, want int) {
		entries, err := f.List(ctx, dir)
		require.NoError(t, err)
		assert.Len(t, entries, want)
	}
	list("dir", 1)
	list("dir/sub", 1)
	s.write("dir/sub/other", "x")
	list("dir/sub", 2)

	list("dir", 1)
	s.write("dir/sub/third", "x")
	f.listings.keep = 0
	list("dir/sub", 3)
}

// A listing which is from before something was written isn't used after that
func TestListWhatWasWritten(t *testing.T) {
	ctx := context.Background()
	for name, write := range map[string]func(f *Fs, o fs.Object) error{
		"Mkdir":   func(f *Fs, o fs.Object) error { return f.Mkdir(ctx, "c/new") },
		"Rmdir":   func(f *Fs, o fs.Object) error { return f.Rmdir(ctx, "c/empty") },
		"Purge":   func(f *Fs, o fs.Object) error { return f.Purge(ctx, "c/sub") },
		"DirMove": func(f *Fs, o fs.Object) error { return f.DirMove(ctx, f, "c/sub", "d/moved") },
		"Remove":  func(f *Fs, o fs.Object) error { return o.Remove(ctx) },
		"Update": func(f *Fs, o fs.Object) error {
			return o.Update(ctx, strings.NewReader("longer"), upload("c/file", "longer"))
		},
		"Put": func(f *Fs, o fs.Object) error {
			_, err := f.Put(ctx, strings.NewReader("x"), upload("c/new", "x"))
			return err
		},
		"Move":       func(f *Fs, o fs.Object) error { _, err := f.Move(ctx, o, "d/moved"); return err },
		"Copy":       func(f *Fs, o fs.Object) error { _, err := f.Copy(ctx, o, "d/copied"); return err },
		"PutInParts": func(f *Fs, o fs.Object) error { return copyInChunks(ctx, f, "c/new", "content") },
		"PutStream":  func(f *Fs, o fs.Object) error { return stream(ctx, f, "c/new", "content") },
		"SetModTime": func(f *Fs, o fs.Object) error { return o.SetModTime(ctx, time.Unix(1700000000, 0)) },
	} {
		for when, list := range map[string]func(s *fakeServer, f *Fs, write func()){
			"AfterTree": func(s *fakeServer, f *Fs, write func()) {
				for _, dir := range []string{"", "a", "b"} {
					_, err := f.List(ctx, dir)
					require.NoError(t, err)
				}
				write()
			},
			"DuringTree": func(s *fakeServer, f *Fs, write func()) {
				for _, dir := range []string{"", "a"} {
					_, err := f.List(ctx, dir)
					require.NoError(t, err)
				}
				s.hookOnce(treeRoute, func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
					serve(w, r)
					write()
				})
				_, err := f.List(ctx, "b")
				require.NoError(t, err)
			},
			"DuringList": func(s *fakeServer, f *Fs, write func()) {
				s.hookOnce(treeRoute, func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
					serve(w, r)
					write()
				})
				_, _ = f.List(ctx, "c")
			},
			"DuringListR": func(s *fakeServer, f *Fs, write func()) {
				s.hookOnce(treeRoute, func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
					serve(w, r)
					write()
				})
				_, _ = listAll(f, "")
			},
		} {
			t.Run(name+"/"+when, func(t *testing.T) {
				s := newFakeServer(t)
				for _, remote := range []string{"a/file", "b/file", "c/file", "c/sub/file", "d/file"} {
					s.write("root/"+remote, "x")
				}
				s.mkdir("root/c/empty")
				f := s.mustFs("root")
				o, err := f.NewObject(ctx, "c/file")
				require.NoError(t, err)
				list(s, f, func() { assert.NoError(t, write(f, o)) })
				assert.Equal(t, s.entries("root"), walkAll(t, f))
				require.NoError(t, f.Mkdir(ctx, "c/sub/last"))
				_, isNew := s.named(s.mkdir("root/c/sub").ID, "last")
				assert.Nil(t, isNew)
				assert.Contains(t, strings.Join(s.entries("root"), ""), "c/sub/last/")
			})
		}
	}
}

// Another client may have put a folder in the place of one that is in the
// directory cache
func TestReplacedFolder(t *testing.T) {
	ctx := context.Background()
	for name, test := range map[string]struct {
		do   func(t *testing.T, f *Fs, src fs.Object) error
		want map[string]string // contents after it if it changes them
	}{
		"List": {do: func(t *testing.T, f *Fs, src fs.Object) error {
			entries, err := f.List(ctx, "dir")
			assert.Len(t, entries, 1)
			return err
		}},
		"ListR": {do: func(t *testing.T, f *Fs, src fs.Object) error {
			entries, err := listAll(f, "dir")
			assert.Len(t, entries, 1)
			return err
		}},
		"NewObject": {do: func(t *testing.T, f *Fs, src fs.Object) error {
			_, err := f.NewObject(ctx, "dir/file")
			return err
		}},
		"Mkdir": {do: func(t *testing.T, f *Fs, src fs.Object) error { return f.Mkdir(ctx, "dir/sub") }},
		"Purge": {
			do:   func(t *testing.T, f *Fs, src fs.Object) error { return f.Purge(ctx, "dir") },
			want: map[string]string{"src": "source"},
		},
		"Copy": {
			do:   func(t *testing.T, f *Fs, src fs.Object) error { _, err := f.Copy(ctx, src, "dir/dst"); return err },
			want: map[string]string{"src": "source", "root/dir/file": "new", "root/dir/dst": "source"},
		},
		"Move": {
			do:   func(t *testing.T, f *Fs, src fs.Object) error { _, err := f.Move(ctx, src, "dir/dst"); return err },
			want: map[string]string{"root/dir/file": "new", "root/dir/dst": "source"},
		},
		"DirMove": {
			do:   func(t *testing.T, f *Fs, src fs.Object) error { return f.DirMove(ctx, f, "dir", "other") },
			want: map[string]string{"src": "source", "root/other/file": "new"},
		},
		"DirMoveTo": { // another remote of the same workspace
			do: func(t *testing.T, f *Fs, src fs.Object) error {
				return src.Fs().(*Fs).DirMove(ctx, f, "dir", "other")
			},
			want: map[string]string{"src": "source", "other/file": "new"},
		},
		"Put": {
			do: func(t *testing.T, f *Fs, src fs.Object) error {
				_, err := f.Put(ctx, strings.NewReader("x"), upload("dir/dst", "x"))
				assert.True(t, fserrors.IsRetryError(err), "rclone has to send it again")
				_, err = f.Put(ctx, strings.NewReader("x"), upload("dir/dst", "x"))
				return err
			},
			want: map[string]string{"src": "source", "root/dir/file": "new", "root/dir/dst": "x"},
		},
		"PutInParts": {
			do:   func(t *testing.T, f *Fs, src fs.Object) error { return copyInChunks(ctx, f, "dir/dst", "content") },
			want: map[string]string{"src": "source", "root/dir/file": "new", "root/dir/dst": "content"},
		},
		"PutStream": {
			do:   func(t *testing.T, f *Fs, src fs.Object) error { return stream(ctx, f, "dir/dst", "content") },
			want: map[string]string{"src": "source", "root/dir/file": "new", "root/dir/dst": "content"},
		},
		"PutStreamSmall": {
			do:   func(t *testing.T, f *Fs, src fs.Object) error { return stream(ctx, f, "dir/dst", "x") },
			want: map[string]string{"src": "source", "root/dir/file": "new", "root/dir/dst": "x"},
		},
	} {
		for _, replaced := range []string{"root/dir", "root"} {
			t.Run(name+"/"+replaced, func(t *testing.T) {
				s := newFakeServer(t)
				s.write("root/dir/file", "old")
				s.write("src", "source")
				src, err := s.mustFs("").NewObject(ctx, "src")
				require.NoError(t, err)
				f := s.mustFs("root")
				_, err = f.List(ctx, "dir")
				require.NoError(t, err)
				s.remove(replaced)
				s.write("root/dir/file", "new")
				require.NoError(t, test.do(t, f, src))
				if test.want == nil {
					test.want = map[string]string{"src": "source", "root/dir/file": "new"}
				}
				assert.Equal(t, test.want, s.contents())
			})
		}
	}
}

// Not all of a folder is never taken for all of it
func TestListErrors(t *testing.T) {
	ctx := context.Background()
	s := newFakeServer(t)
	for i := range 8 {
		s.write(fmt.Sprintf("root/a/%d", i), "x")
		s.write(fmt.Sprintf("root/b/%d", i), "x")
	}
	f := s.mustFs("root")
	s.mkdir("root/b").locked = true
	_, err := f.List(ctx, "b")
	assert.ErrorContains(t, err, "folder_locked")
	entries, err := listAll(f, "")
	assert.ErrorContains(t, err, "folder_locked")
	assert.Len(t, entries, 2+8, "all of the others")
	s.mkdir("root/b").locked = false

	s.maxFiles = 10
	s.hookOnce(treeRoute, func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
		serve(w, r)
		s.remove("root/b")
	})
	_, err = listAll(f, "")
	assert.ErrorContains(t, err, "removed")
	assert.NotErrorIs(t, err, fs.ErrorDirNotFound, "that would be an empty one")

	_, err = f.List(ctx, "b")
	assert.ErrorIs(t, err, fs.ErrorDirNotFound)
}

func TestNewTree(t *testing.T) {
	s := newFakeServer(t)
	s.write("one", "x")
	s.write("sub/two", "x")
	for name, damage := range map[string]func(r *api.TreeResponse){
		"None":            func(r *api.TreeResponse) {},
		"FileColumn":      func(r *api.TreeResponse) { r.Files.Hash = r.Files.Hash[1:] },
		"FolderColumn":    func(r *api.TreeResponse) { r.Folders.Closed = r.Folders.Closed[1:] },
		"MoreCounted":     func(r *api.TreeResponse) { r.Files.N[1]++ },
		"FewerCounted":    func(r *api.TreeResponse) { r.Files.N = r.Files.N[:1] },
		"NegativeCount":   func(r *api.TreeResponse) { r.Files.N = []int{3, -1} },
		"ParentAfter":     func(r *api.TreeResponse) { r.Folders.Parent[1] = 1 },
		"MissingMimeType": func(r *api.TreeResponse) { r.Mimes = r.Mimes[1:] },
		"NoFolders":       func(r *api.TreeResponse) { *r = api.TreeResponse{} },
	} {
		t.Run(name, func(t *testing.T) {
			r := s.treeOf(s.folders[""], depthAll, 10)
			damage(r)
			_, err := newTree(r)
			if name == "None" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, "bad tree")
			}
		})
	}
}
