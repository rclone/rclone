package dosya

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/lib/multipart"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

const partRoute = "PUT /api/upload/{id}/part/{part}"

// copyInChunks uploads a file with the ChunkWriter, as multi-thread copies do
func copyInChunks(ctx context.Context, f *Fs, remote, content string) error {
	src := upload(remote, content)
	_, err := multipart.UploadMultipart(ctx, src, strings.NewReader(content), multipart.UploadMultipartOptions{Open: f})
	return err
}

// stream uploads a file without telling its size
func stream(ctx context.Context, f *Fs, remote, content string) error {
	if f.opt.UploadCutoff > 0 {
		f.opt.UploadCutoff = 3
	}
	src := object.NewStaticObjectInfo(remote, time.Unix(1650000000, 0), -1, true, nil, nil)
	o, err := f.PutStream(ctx, strings.NewReader(content), src)
	if err == nil && o.Size() != int64(len(content)) {
		err = fmt.Errorf("size is %d", o.Size())
	}
	return err
}

// watchParts notes the most parts there are at the same time and those that
// arrive before one is done
func watchParts(s *fakeServer) (most *int, early *[]string) {
	most, early = new(int), new([]string)
	now, done := 0, false
	s.hook(partRoute, func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
		s.mu.Lock()
		if now > 0 && !done {
			*early = append(*early, r.PathValue("part"))
		}
		now++
		*most = max(*most, now)
		s.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		serve(w, r)
		s.mu.Lock()
		now--
		done = true
		s.mu.Unlock()
	})
	return most, early
}

func TestUploadInParts(t *testing.T) {
	ctx := context.Background()
	const content = "0123456789abcdefghijklmnopqrstuvwxyz"
	for name, put := range map[string]func(f *Fs, content string) error{
		"Put": func(f *Fs, content string) error {
			_, err := f.Put(ctx, strings.NewReader(content), upload("dir/file", content))
			return err
		},
		"OpenChunkWriter": func(f *Fs, content string) error { return copyInChunks(ctx, f, "dir/file", content) },
		"PutStream":       func(f *Fs, content string) error { return stream(ctx, f, "dir/file", content) },
	} {
		for _, size := range []int{1, 4, 5, 6, 10, 36} {
			t.Run(fmt.Sprint(name, size), func(t *testing.T) {
				for _, parallel := range []bool{false, true} {
					s := newFakeServer(t)
					s.parallel = parallel
					most, early := watchParts(s)
					f := s.mustFs("")
					f.opt.UploadCutoff = -1
					f.opt.UploadConcurrency = 2
					require.NoError(t, put(f, content[:size]))
					assert.Equal(t, map[string]string{"dir/file": content[:size]}, s.contents())
					if name == "OpenChunkWriter" {
						assert.LessOrEqual(t, *most, cap(f.parts))
					} else {
						assert.LessOrEqual(t, *most, 2, "each is held in memory")
					}
					if !parallel {
						assert.Empty(t, *early, "the server starts the upload to the storage with the first part it gets")
					}
					if size == 36 {
						assert.Greater(t, *most, 1)
					}
					o, err := f.NewObject(ctx, "dir/file")
					require.NoError(t, err)
					assert.Equal(t, int64(1650000000), o.ModTime(ctx).Unix())
					require.NoError(t, o.Remove(ctx))
					_, err = f.NewObject(ctx, "dir/file")
					assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
				}
			})
		}
	}
}

func TestUpdateRemovedFile(t *testing.T) {
	ctx := context.Background()
	s := newFakeServer(t)
	s.write("dir/file", "old")
	o, err := s.mustFs("").NewObject(ctx, "dir/file")
	require.NoError(t, err)
	s.remove("dir")
	err = o.Update(ctx, strings.NewReader("new"), upload("dir/file", "new"))
	assert.True(t, fserrors.IsRetryError(err), "rclone has to send it again")
	require.NoError(t, o.Update(ctx, strings.NewReader("new"), upload("dir/file", "new")))
	assert.Equal(t, map[string]string{"dir/file": "new"}, s.contents())
}

func TestUploadsShareTheLimit(t *testing.T) {
	s := newFakeServer(t)
	s.parallel = true
	most, _ := watchParts(s)
	f := s.mustFs("")
	f.opt.UploadCutoff = 0
	f.parts = make(chan struct{}, 3)
	var g errgroup.Group
	for i := range 4 {
		g.Go(func() error { return copyInChunks(context.Background(), f, fmt.Sprint(i), strings.Repeat("x", 23)) })
	}
	require.NoError(t, g.Wait())
	assert.Equal(t, 3, *most)
}

func TestUploadPartFails(t *testing.T) {
	const content = "0123456789abc"
	for _, test := range []struct {
		name string
		fail fakeHook
		want string // error
	}{
		{"Lost", func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
			serve(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		}, ""},
		{"Refused", func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
			w.WriteHeader(http.StatusBadRequest)
		}, "couldn't upload part"},
		{"Corrupted", func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
			r.Body = io.NopCloser(strings.NewReader("other"[:r.ContentLength]))
			serve(w, r)
		}, "corrupted"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newFakeServer(t)
			s.hookOnce(partRoute, test.fail)
			err := copyInChunks(context.Background(), s.mustFs(""), "file", content)
			if test.want == "" {
				require.NoError(t, err)
				assert.Equal(t, map[string]string{"file": content}, s.contents())
				return
			}
			assert.ErrorContains(t, err, test.want)
			assert.Empty(t, s.contents())
			assert.Empty(t, s.uploads, "it is aborted")
		})
	}
}

func TestChunkWriter(t *testing.T) {
	ctx := context.Background()
	s := newFakeServer(t)
	f := s.mustFs("")
	info, w, err := f.OpenChunkWriter(ctx, "file", upload("file", "0123456789abc"))
	require.NoError(t, err)
	assert.Equal(t, int64(fakePartSize), info.ChunkSize)
	write := func(n int, chunk string) error {
		_, err := w.WriteChunk(ctx, n, strings.NewReader(chunk))
		return err
	}
	assert.Error(t, write(3, "x"))
	assert.ErrorIs(t, write(0, "0123"), io.ErrUnexpectedEOF)
	require.NoError(t, write(2, "abc"))
	require.NoError(t, write(0, "01234"))
	assert.ErrorIs(t, w.Close(ctx), io.ErrUnexpectedEOF)
	require.NoError(t, write(1, "56789"))
	require.NoError(t, w.Close(ctx))
	assert.Equal(t, map[string]string{"file": "0123456789abc"}, s.contents())

	for _, layout := range []string{"", `,"resumable":{"part_size":5,"total_parts":2}`, `,"resumable":{"part_size":5,"total_parts":4}`} {
		s.hook("POST /api/upload/init", func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
			_, _ = io.WriteString(w, `{"ok":true,"session_id":"upl_1"`+layout+`}`)
		})
		assert.ErrorContains(t, copyInChunks(ctx, f, "file", "0123456789abc"), "invalid multipart layout")
	}
}

// Another client may have used characters which rclone replaces, and that
// file is the one to replace then
func TestUploadOtherSpelling(t *testing.T) {
	ctx := context.Background()
	s := newFakeServer(t)
	s.write("it's", "old")
	f := s.mustFs("")
	_, err := f.Put(ctx, strings.NewReader("new"), upload("it's", "new"))
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"it's": "new"}, s.contents())
	require.NoError(t, copyInChunks(ctx, f, "it's", "newer"))
	require.NoError(t, copyInChunks(ctx, f, "isn't", "another"))
	assert.Equal(t, map[string]string{"it's": "newer", "isn＇t": "another"}, s.contents())
}

func TestPutStreamRequests(t *testing.T) {
	ctx := context.Background()
	s := newFakeServer(t)
	f := s.mustFs("")
	for _, content := range []string{"", "abc"} {
		require.NoError(t, stream(ctx, f, "file", content))
		assert.Equal(t, []string{"PUT /api/upload/file"}, s.requests())
		assert.Equal(t, map[string]string{"file": content}, s.contents())
	}

	broken := errors.New("broken")
	src := object.NewStaticObjectInfo("other", time.Now(), -1, true, nil, nil)
	_, err := f.PutStream(ctx, io.MultiReader(strings.NewReader("0123456789"), iotest.ErrReader(broken)), src)
	require.ErrorIs(t, err, broken)
	assert.False(t, slices.Contains(s.requests(), "POST /api/upload/{id}/complete"))
	assert.Equal(t, map[string]string{"file": "abc"}, s.contents())
	assert.Empty(t, s.uploads)
}
