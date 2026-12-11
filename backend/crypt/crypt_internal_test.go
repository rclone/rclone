package crypt

import (
	"bytes"
	"context"
	"crypto/md5"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/lib/random"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Create a temporary local fs to upload things from

func makeTempLocalFs(t *testing.T) (localFs fs.Fs) {
	localFs, err := fs.TemporaryLocalFs(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, localFs.Rmdir(context.Background(), ""))
	})
	return localFs
}

// Upload a file to a remote
func uploadFile(t *testing.T, f fs.Fs, remote, contents string) (obj fs.Object) {
	inBuf := bytes.NewBufferString(contents)
	t1 := time.Date(2012, time.December, 17, 18, 32, 31, 0, time.UTC)
	upSrc := object.NewStaticObjectInfo(remote, t1, int64(len(contents)), true, nil, nil)
	obj, err := f.Put(context.Background(), inBuf, upSrc)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, obj.Remove(context.Background()))
	})
	return obj
}

// Test the ObjectInfo
func testObjectInfo(t *testing.T, f *Fs, wrap bool) {
	var (
		contents = random.String(100)
		path     = "hash_test_object"
		ctx      = context.Background()
	)
	if wrap {
		path = "_wrap"
	}

	localFs := makeTempLocalFs(t)

	obj := uploadFile(t, localFs, path, contents)

	// encrypt the data
	inBuf := bytes.NewBufferString(contents)
	var outBuf bytes.Buffer
	enc, err := f.cipher.newEncrypter(inBuf, nil)
	require.NoError(t, err)
	nonce := enc.nonce // read the nonce at the start
	_, err = io.Copy(&outBuf, enc)
	require.NoError(t, err)

	var oi fs.ObjectInfo = obj
	if wrap {
		// wrap the object in an fs.ObjectUnwrapper if required
		oi = fs.NewOverrideRemote(oi, "new_remote")
	}

	// wrap the object in a crypt for upload using the nonce we
	// saved from the encrypter
	src := f.newObjectInfo(oi, nonce)

	// Test ObjectInfo methods
	if !f.opt.NoDataEncryption {
		assert.Equal(t, int64(outBuf.Len()), src.Size())
	}
	assert.Equal(t, f, src.Fs())
	assert.NotEqual(t, path, src.Remote())

	// Test ObjectInfo.Hash
	wantHash := md5.Sum(outBuf.Bytes())
	if f.opt.NoDataEncryption {
		// If the data isn't encrypted, the hash should be that of the plaintext
		wantHash = md5.Sum([]byte(contents))
	}
	gotHash, err := src.Hash(ctx, hash.MD5)
	require.NoError(t, err)
	assert.Equal(t, fmt.Sprintf("%x", wantHash), gotHash)
}

// Test ObjectInfo.Hash doesn't panic when the source is an
// fs.OverrideRemote which wraps an fs.ObjectInfo that isn't an fs.Object
func TestObjectInfoHashOverrideRemoteNotObject(t *testing.T) {
	src := object.NewStaticObjectInfo("file", time.Now(), 3, true, nil, nil)
	oi := (&Fs{}).newObjectInfo(fs.NewOverrideRemote(src, "new_remote"), nonce{})
	gotHash, err := oi.Hash(context.Background(), hash.MD5)
	require.NoError(t, err)
	assert.Equal(t, "", gotHash)
}

func testComputeHash(t *testing.T, f *Fs) {
	var (
		contents = random.String(100)
		path     = "compute_hash_test"
		ctx      = context.Background()
		hashType = f.Fs.Hashes().GetOne()
	)

	if hashType == hash.None {
		t.Skipf("%v: does not support hashes", f.Fs)
	}

	localFs := makeTempLocalFs(t)

	// Upload a file to localFs as a test object
	localObj := uploadFile(t, localFs, path, contents)

	// Upload the same data to the remote Fs also
	remoteObj := uploadFile(t, f, path, contents)

	// Calculate the expected Hash of the remote object
	computedHash, err := f.ComputeHash(ctx, remoteObj.(*Object), localObj, hashType)
	require.NoError(t, err)

	// Test computed hash matches remote object hash
	remoteObjHash, err := remoteObj.(*Object).Object.Hash(ctx, hashType)
	require.NoError(t, err)
	assert.Equal(t, remoteObjHash, computedHash)
}

// InternalTest is called by fstests.Run to extra tests
func (f *Fs) InternalTest(t *testing.T) {
	t.Run("ObjectInfo", func(t *testing.T) { testObjectInfo(t, f, false) })
	t.Run("ObjectInfoWrap", func(t *testing.T) { testObjectInfo(t, f, true) })
	t.Run("ComputeHash", func(t *testing.T) { testComputeHash(t, f) })
}

// recordingFs wraps an fs.Fs and records the options passed to Put
type recordingFs struct {
	fs.Fs
	putOptions [][]fs.OpenOption
}

func (r *recordingFs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	r.putOptions = append(r.putOptions, append([]fs.OpenOption(nil), options...))
	return r.Fs.Put(ctx, in, src, options...)
}

func hashesOptions(options []fs.OpenOption) (out []*fs.HashesOption) {
	for _, option := range options {
		if ho, ok := option.(*fs.HashesOption); ok {
			out = append(out, ho)
		}
	}
	return out
}

// Test the HashesOption crypt passes to the underlying Put
func TestPutPassesHashesOption(t *testing.T) {
	ctx := context.Background()
	enc, err := NewNameEncoding("base32")
	require.NoError(t, err)
	cipher, err := newCipher(NameEncryptionOff, "potato", "", true, enc)
	require.NoError(t, err)

	newCrypt := func() (*Fs, *recordingFs) {
		rec := &recordingFs{Fs: makeTempLocalFs(t)}
		return &Fs{Fs: rec, cipher: cipher}, rec
	}
	put := func(t *testing.T, f *Fs, ctx context.Context, remote string, options ...fs.OpenOption) {
		src := object.NewStaticObjectInfo(remote, time.Now(), 5, true, nil, nil)
		o, err := f.Put(ctx, bytes.NewBufferString("hello"), src, options...)
		require.NoError(t, err)
		require.NoError(t, o.Remove(ctx))
	}

	t.Run("AddsVerificationHash", func(t *testing.T) {
		f, rec := newCrypt()
		put(t, f, ctx, "a")
		require.Len(t, rec.putOptions, 1)
		hos := hashesOptions(rec.putOptions[0])
		require.Len(t, hos, 1)
		assert.Equal(t, hash.NewHashSet(rec.Fs.Hashes().GetOne()), hos[0].Hashes)
	})

	t.Run("MergesCallerHashesOption", func(t *testing.T) {
		f, rec := newCrypt()
		caller := &fs.HashesOption{Hashes: hash.NewHashSet(hash.SHA1)}
		callerSlice := []fs.OpenOption{caller}
		put(t, f, ctx, "b", callerSlice...)
		require.Len(t, rec.putOptions, 1)
		hos := hashesOptions(rec.putOptions[0])
		require.Len(t, hos, 1)
		want := hash.NewHashSet(rec.Fs.Hashes().GetOne())
		want.Add(hash.SHA1)
		assert.Equal(t, want, hos[0].Hashes)
		// the caller's option and slice are left as they were
		assert.Equal(t, hash.NewHashSet(hash.SHA1), caller.Hashes)
		assert.Len(t, callerSlice, 1)
	})

	t.Run("IgnoreChecksum", func(t *testing.T) {
		f, rec := newCrypt()
		ictx, ci := fs.AddConfig(ctx)
		ci.IgnoreChecksum = true
		put(t, f, ictx, "c")
		require.Len(t, rec.putOptions, 1)
		assert.Empty(t, hashesOptions(rec.putOptions[0]))
	})
}
