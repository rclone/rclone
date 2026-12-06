package proxy

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/filter"
	"github.com/rclone/rclone/fs/rc"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func TestRun(t *testing.T) {
	opt := Opt
	cmd := "go run proxy_code.go"
	opt.AuthProxy = cmd
	p := New(context.Background(), &opt, &vfscommon.Opt)

	t.Run("Normal", func(t *testing.T) {
		config, rcParams, err := p.run(map[string]string{
			"type": "ftp",
			"user": "me",
			"pass": "pass",
			"host": "127.0.0.1",
		})
		require.NoError(t, err)
		assert.Empty(t, rcParams)
		assert.Equal(t, configmap.Simple{
			"type":  "ftp",
			"user":  "me-test",
			"pass":  "pass",
			"host":  "127.0.0.1",
			"_root": "",
		}, config)
	})

	t.Run("ClientIP", func(t *testing.T) {
		config, rcParams, err := p.run(map[string]string{
			"type":      "ftp",
			"user":      "me",
			"pass":      "pass",
			"host":      "127.0.0.1",
			"client_ip": "192.0.2.1",
		})
		require.NoError(t, err)
		assert.Empty(t, rcParams)
		assert.Equal(t, configmap.Simple{
			"type":      "ftp",
			"user":      "me-test",
			"pass":      "pass",
			"host":      "127.0.0.1",
			"client_ip": "192.0.2.1",
			"_root":     "",
		}, config)
	})

	t.Run("Error", func(t *testing.T) {
		config, rcParams, err := p.run(map[string]string{
			"error": "potato",
		})
		assert.Nil(t, config)
		assert.Nil(t, rcParams)
		require.Error(t, err)
		require.Contains(t, err.Error(), "potato")
	})

	t.Run("NonStringBackendValue", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			raw  string
		}{
			{"number", `{"type":"local","_root":"","port":22}`},
			{"bool", `{"type":"local","_root":"","links":true}`},
			{"object", `{"type":"local","_root":"","extra":{"k":"v"}}`},
			{"array", `{"type":"local","_root":"","extra":["a"]}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("RCLONE_TEST_PROXY_RAW_JSON", tc.raw)
				config, rcParams, err := p.run(map[string]string{"user": "me"})
				assert.Nil(t, config)
				assert.Nil(t, rcParams)
				require.Error(t, err)
			})
		}
	})

	t.Run("Obscure", func(t *testing.T) {
		config, rcParams, err := p.run(map[string]string{
			"type":     "ftp",
			"user":     "me",
			"pass":     "pass",
			"host":     "127.0.0.1",
			"_obscure": "pass,user",
		})
		require.NoError(t, err)
		assert.Empty(t, rcParams)
		config["user"] = obscure.MustReveal(config["user"])
		config["pass"] = obscure.MustReveal(config["pass"])
		assert.Equal(t, configmap.Simple{
			"type":     "ftp",
			"user":     "me-test",
			"pass":     "pass",
			"host":     "127.0.0.1",
			"_obscure": "pass,user",
			"_root":    "",
		}, config)
	})

	t.Run("ConfigAndFilterExtracted", func(t *testing.T) {
		t.Setenv("RCLONE_TEST_PROXY_FILTER", `{"IncludeRule":["data/**","backup/**"]}`)
		t.Setenv("RCLONE_TEST_PROXY_CONFIG", `{"IgnoreCaseSync":true}`)
		config, rcParams, err := p.run(map[string]string{
			"type":  "local",
			"user":  "me",
			"pass":  "pass",
			"links": "true",
		})
		require.NoError(t, err)
		assert.Equal(t, configmap.Simple{
			"type":  "local",
			"user":  "me-test",
			"pass":  "pass",
			"_root": "",
			"links": "true",
		}, config)
		assert.NotContains(t, config, "_filter")
		assert.NotContains(t, config, "_config")
		assert.Equal(t, rc.Params{
			"_filter": rc.Params{"IncludeRule": []any{"data/**", "backup/**"}},
			"_config": rc.Params{"IgnoreCaseSync": true},
		}, rcParams)
	})

	const testUser = "testUser"
	const testPass = "testPass"
	const testIP = "192.0.2.1"
	const testAddr = testIP + ":1024"
	const otherAddr = "198.51.100.1:1024"

	t.Run("CacheKey", func(t *testing.T) {
		// The source port differs on every connection so it must not
		// affect the cache key, otherwise the proxy would be run for
		// every connection rather than once per client.
		assert.Equal(t,
			generateCacheKey(testUser, testPass, authPassword, ipFromAddr(testIP+":1024")),
			generateCacheKey(testUser, testPass, authPassword, ipFromAddr(testIP+":2048")))

		// A different client IP must produce a different key so the
		// proxy is consulted again
		assert.NotEqual(t,
			generateCacheKey(testUser, testPass, authPassword, ipFromAddr(testAddr)),
			generateCacheKey(testUser, testPass, authPassword, ipFromAddr(otherAddr)))

		// The same credential presented by a different method must
		// produce a different key, otherwise a public key, which isn't
		// a secret, sent as a password would hit the entry made when
		// its owner logged in with it and skip the proxy.
		assert.NotEqual(t,
			generateCacheKey(testUser, testPass, authPublicKey, ipFromAddr(testAddr)),
			generateCacheKey(testUser, testPass, authPassword, ipFromAddr(testAddr)))
		assert.NotEqual(t,
			generateCacheKey(testUser, "", authAccessKey, ipFromAddr(testAddr)),
			generateCacheKey(testUser, "", authPassword, ipFromAddr(testAddr)))
	})

	t.Run("call w/Password", func(t *testing.T) {
		// check cache empty
		assert.Equal(t, 0, p.vfsCache.Entries())
		defer p.vfsCache.Clear()

		passwordBytes := []byte(testPass)
		value, err := p.call(testUser, testPass, authPassword, testIP)
		require.NoError(t, err)
		entry, ok := value.(cacheEntry)
		require.True(t, ok)

		// check hash is correct in entry
		assert.Equal(t, entry.pwHash, sha256.Sum256(passwordBytes))
		require.NotNil(t, entry.vfs)
		f := entry.vfs.Fs()
		require.NotNil(t, f)
		cacheKey := generateCacheKey(testUser, testPass, authPassword, testIP)
		assert.Equal(t, "proxy-"+cacheKey, f.Name())
		assert.True(t, strings.HasPrefix(f.String(), "Local file system"))

		// check it is in the cache
		assert.Equal(t, 1, p.vfsCache.Entries())
		cacheValue, ok := p.vfsCache.GetMaybe(cacheKey)
		assert.True(t, ok)
		assert.Equal(t, value, cacheValue)
	})

	t.Run("Call w/Password", func(t *testing.T) {
		// check cache empty
		assert.Equal(t, 0, p.vfsCache.Entries())
		defer p.vfsCache.Clear()

		cacheKey := generateCacheKey(testUser, testPass, authPassword, testIP)
		vfs, vfsKey, err := p.Call(testUser, testPass, false, testAddr)
		require.NoError(t, err)
		require.NotNil(t, vfs)
		assert.Equal(t, "proxy-"+cacheKey, vfs.Fs().Name())
		assert.Equal(t, cacheKey, vfsKey)

		// check it is in the cache
		assert.Equal(t, 1, p.vfsCache.Entries())
		cacheValue, ok := p.vfsCache.GetMaybe(cacheKey)
		assert.True(t, ok)
		cached, ok := cacheValue.(cacheEntry)
		assert.True(t, ok)
		assert.Equal(t, vfs, cached.vfs)

		// Test Get works while we have something in the cache
		t.Run("Get", func(t *testing.T) {
			assert.Equal(t, vfs, p.Get(cacheKey))
			assert.Nil(t, p.Get("unknown"))
		})

		// now try again from the cache
		vfs, vfsKey, err = p.Call(testUser, testPass, false, testAddr)
		require.NoError(t, err)
		require.NotNil(t, vfs)
		assert.Equal(t, "proxy-"+cacheKey, vfs.Fs().Name())
		assert.Equal(t, cacheKey, vfsKey)

		// check cache is at the same level
		assert.Equal(t, 1, p.vfsCache.Entries())

		// A different password produces a different cache key, so it
		// creates a fresh cache entry rather than hitting the existing
		// one. Authentication itself is the proxy script's job.
		vfs2, vfsKey2, err := p.Call(testUser, testPass+"different", false, testAddr)
		require.NoError(t, err)
		require.NotNil(t, vfs2)
		assert.NotEqual(t, cacheKey, vfsKey2)
		assert.Equal(t, 2, p.vfsCache.Entries())

		// The underlying fs.Fs must also be a fresh instance from fs/cache
		if vfs.Fs() == vfs2.Fs() {
			t.Error("fs/cache returned the stale backend after auth change")
		}

		// A different client IP also produces a different cache key, so
		// the proxy is consulted again rather than the cached backend
		// being reused - the proxy may be filtering on the IP.
		vfs3, vfsKey3, err := p.Call(testUser, testPass, false, otherAddr)
		require.NoError(t, err)
		require.NotNil(t, vfs3)
		assert.NotEqual(t, cacheKey, vfsKey3)
		assert.Equal(t, 3, p.vfsCache.Entries())

		// If a cached entry's pwHash somehow doesn't match the supplied
		// auth (eg a hash collision on the cache key), Call must reject
		// it. Simulate by corrupting the cached pwHash.
		entry := cacheEntry{vfs: vfs, pwHash: sha256.Sum256([]byte("tampered")), refreshed: new(atomic.Int64)}
		entry.refreshed.Store(time.Now().UnixNano())
		p.vfsCache.Put(cacheKey, entry)
		vfs, vfsKey, err = p.Call(testUser, testPass, false, testAddr)
		require.Error(t, err)
		require.Contains(t, err.Error(), "incorrect password")
		require.Nil(t, vfs)
		require.Equal(t, "", vfsKey)
	})

	t.Run("Call w/o Address", func(t *testing.T) {
		// A client with no address, eg on a unix socket, must still
		// authenticate
		assert.Equal(t, 0, p.vfsCache.Entries())
		defer p.vfsCache.Clear()

		vfs, vfsKey, err := p.Call(testUser, testPass, false, "")
		require.NoError(t, err)
		require.NotNil(t, vfs)
		assert.Equal(t, generateCacheKey(testUser, testPass, authPassword, ""), vfsKey)
		assert.Equal(t, 1, p.vfsCache.Entries())
	})

	t.Run("Call revalidates", func(t *testing.T) {
		assert.Equal(t, 0, p.vfsCache.Entries())
		defer p.vfsCache.Clear()
		oldRevalidate := revalidateInterval
		defer func() { revalidateInterval = oldRevalidate }()

		VFS, _, err := p.Call(testUser, testPass, false, testAddr)
		require.NoError(t, err)

		// A recently confirmed entry is used without asking the proxy
		t.Setenv("RCLONE_TEST_PROXY_REVOKED", testUser)
		VFS2, _, err := p.Call(testUser, testPass, false, testAddr)
		require.NoError(t, err, "cached entry should still be trusted")
		assert.Same(t, VFS, VFS2)

		// Once old enough the proxy is asked again and can revoke the user
		revalidateInterval = 0
		_, _, err = p.Call(testUser, testPass, false, testAddr)
		require.ErrorContains(t, err, "revoked")

		// A user the proxy still allows keeps the cached backend
		t.Setenv("RCLONE_TEST_PROXY_REVOKED", "")
		VFS3, _, err := p.Call(testUser, testPass, false, testAddr)
		require.NoError(t, err)
		assert.Same(t, VFS, VFS3)
		assert.Equal(t, 1, p.vfsCache.Entries())
	})

	privateKey, privateKeyErr := rsa.GenerateKey(rand.Reader, 2048)
	if privateKeyErr != nil {
		fs.Fatal(nil, "error generating test private key "+privateKeyErr.Error())
	}
	publicKey, publicKeyError := ssh.NewPublicKey(&privateKey.PublicKey)
	if publicKeyError != nil {
		fs.Fatal(nil, "error generating test public key "+publicKeyError.Error())
	}

	publicKeyString := base64.StdEncoding.EncodeToString(publicKey.Marshal())

	t.Run("Call w/PublicKey", func(t *testing.T) {
		// check cache empty
		assert.Equal(t, 0, p.vfsCache.Entries())
		defer p.vfsCache.Clear()

		value, err := p.call(testUser, publicKeyString, authPublicKey, testIP)
		require.NoError(t, err)
		entry, ok := value.(cacheEntry)
		require.True(t, ok)

		// check publicKey is correct in entry
		require.NoError(t, err)
		require.NotNil(t, entry.vfs)
		f := entry.vfs.Fs()
		require.NotNil(t, f)
		cacheKey := generateCacheKey(testUser, publicKeyString, authPublicKey, testIP)
		assert.Equal(t, "proxy-"+cacheKey, f.Name())
		assert.True(t, strings.HasPrefix(f.String(), "Local file system"))

		// check it is in the cache
		assert.Equal(t, 1, p.vfsCache.Entries())
		cacheValue, ok := p.vfsCache.GetMaybe(cacheKey)
		assert.True(t, ok)
		assert.Equal(t, value, cacheValue)
	})

	t.Run("call w/PublicKey", func(t *testing.T) {
		// check cache empty
		assert.Equal(t, 0, p.vfsCache.Entries())
		defer p.vfsCache.Clear()

		cacheKey := generateCacheKey(testUser, publicKeyString, authPublicKey, testIP)
		vfs, vfsKey, err := p.Call(
			testUser,
			publicKeyString,
			true,
			testAddr,
		)
		require.NoError(t, err)
		require.NotNil(t, vfs)
		assert.Equal(t, "proxy-"+cacheKey, vfs.Fs().Name())
		assert.Equal(t, cacheKey, vfsKey)

		// check it is in the cache
		assert.Equal(t, 1, p.vfsCache.Entries())
		cacheValue, ok := p.vfsCache.GetMaybe(cacheKey)
		assert.True(t, ok)
		cached, ok := cacheValue.(cacheEntry)
		assert.True(t, ok)
		assert.Equal(t, vfs, cached.vfs)

		// Test Get works while we have something in the cache
		t.Run("Get", func(t *testing.T) {
			assert.Equal(t, vfs, p.Get(cacheKey))
			assert.Nil(t, p.Get("unknown"))
		})

		// now try again from the cache
		vfs, vfsKey, err = p.Call(testUser, publicKeyString, true, testAddr)
		require.NoError(t, err)
		require.NotNil(t, vfs)
		assert.Equal(t, "proxy-"+cacheKey, vfs.Fs().Name())
		assert.Equal(t, cacheKey, vfsKey)

		// check cache is at the same level
		assert.Equal(t, 1, p.vfsCache.Entries())

		// A different public key produces a different cache key, so it
		// creates a fresh cache entry rather than hitting the existing
		// one. Authentication itself is the proxy script's job.
		vfs2, vfsKey2, err := p.Call(testUser, publicKeyString+"different", true, testAddr)
		require.NoError(t, err)
		require.NotNil(t, vfs2)
		assert.NotEqual(t, cacheKey, vfsKey2)
		assert.Equal(t, 2, p.vfsCache.Entries())

		// The underlying fs.Fs must be a fresh instance from fs/cache
		if vfs.Fs() == vfs2.Fs() {
			t.Error("fs/cache returned the stale backend after public key change")
		}

		// If a cached entry's pwHash somehow doesn't match the supplied
		// auth (eg a hash collision on the cache key), Call must reject
		// it. Simulate by corrupting the cached pwHash.
		entry := cacheEntry{vfs: vfs, kind: authPublicKey, pwHash: sha256.Sum256([]byte("tampered")), refreshed: new(atomic.Int64)}
		entry.refreshed.Store(time.Now().UnixNano())
		p.vfsCache.Put(cacheKey, entry)
		vfs, vfsKey, err = p.Call(testUser, publicKeyString, true, testAddr)
		require.Error(t, err)
		require.Contains(t, err.Error(), "incorrect public key")
		require.Nil(t, vfs)
		require.Equal(t, "", vfsKey)
	})

	t.Run("Call w/PublicKey as Password", func(t *testing.T) {
		// A public key isn't a secret, so once its owner has logged in
		// with it anyone who knows it must not be able to send it as a
		// password from the same address and get the cached backend
		// without the proxy being asked whether that password is valid.
		assert.Equal(t, 0, p.vfsCache.Entries())
		defer p.vfsCache.Clear()

		vfs, vfsKey, err := p.Call(testUser, publicKeyString, true, testAddr)
		require.NoError(t, err)
		require.NotNil(t, vfs)
		assert.Equal(t, 1, p.vfsCache.Entries())

		// The proxy must be consulted, which shows up as a fresh cache
		// entry with a different key and backend
		vfs2, vfsKey2, err := p.Call(testUser, publicKeyString, false, testAddr)
		require.NoError(t, err)
		require.NotNil(t, vfs2)
		assert.NotEqual(t, vfsKey, vfsKey2)
		assert.Equal(t, 2, p.vfsCache.Entries())
		if vfs.Fs() == vfs2.Fs() {
			t.Error("password login got the backend created for a public key login")
		}

		// A cached entry of the wrong kind must be rejected even if
		// the cache key somehow matches (eg a hash collision).
		entry := cacheEntry{vfs: vfs2, kind: authPublicKey, pwHash: sha256.Sum256([]byte(publicKeyString)), refreshed: new(atomic.Int64)}
		entry.refreshed.Store(time.Now().UnixNano())
		p.vfsCache.Put(vfsKey2, entry)
		vfs2, vfsKey2, err = p.Call(testUser, publicKeyString, false, testAddr)
		require.Error(t, err)
		require.Contains(t, err.Error(), "incorrect password")
		require.Nil(t, vfs2)
		require.Equal(t, "", vfsKey2)
	})
}

// TestCallAccessKeyConcurrentRefresh checks that concurrent refreshes
// which all see a rotated secret end up sharing one backend and one
// cache entry rather than the later ones retiring the entry an
// earlier one created and returned.
func TestCallAccessKeyConcurrentRefresh(t *testing.T) {
	opt := Opt
	opt.AuthProxy = "go run proxy_code.go"
	p := New(context.Background(), &opt, &vfscommon.Opt)
	defer p.Shutdown()
	const remoteAddr = "192.0.2.1:1234"

	oldInterval := accessKeyRefreshInterval
	accessKeyRefreshInterval = 0
	defer func() { accessKeyRefreshInterval = oldInterval }()

	VFS, _, err := p.CallAccessKey("CONCURRENT", remoteAddr, false)
	require.NoError(t, err)

	// Rotate the secret then refresh from many goroutines at once
	t.Setenv("RCLONE_TEST_PROXY_SECRET_SUFFIX", "-rotated")
	const n = 8
	results := make([]*vfs.VFS, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			newVFS, secret, err := p.CallAccessKey("CONCURRENT", remoteAddr, true)
			assert.NoError(t, err)
			assert.Equal(t, "CONCURRENT-rotated", secret)
			results[i] = newVFS
		})
	}
	wg.Wait()

	// Every caller must have got the same backend and only one
	// entry was retired
	for i := range n {
		assert.Same(t, VFS, results[i], "goroutine %d got a different backend", i)
	}
	assert.Equal(t, 2, p.vfsCache.Entries())
}

func TestIPFromAddr(t *testing.T) {
	for _, test := range []struct {
		in   string
		want string
	}{
		{"192.0.2.1:1024", "192.0.2.1"},
		{"[2001:db8::1]:1024", "2001:db8::1"},
		{"[::ffff:192.0.2.1]:1024", "192.0.2.1"},
		{"[fe80::1%eth0]:1024", "fe80::1%eth0"},
		{"/tmp/rclone.sock", ""},
		{"/tmp/foo:bar.sock", ""},
		{`C:\Users\me\rclone.sock`, ""},
		{"@", ""},
		{"<nil>", ""},
		{"", ""},
	} {
		assert.Equal(t, test.want, ipFromAddr(test.in), test.in)
	}
}

func TestCallAccessKey(t *testing.T) {
	opt := Opt
	opt.AuthProxy = "go run proxy_code.go"
	p := New(context.Background(), &opt, &vfscommon.Opt)
	defer p.Shutdown()
	const remoteAddr = "192.0.2.1:1234"

	// Disable refresh rate limiting for this test
	oldInterval := accessKeyRefreshInterval
	accessKeyRefreshInterval = 0
	defer func() { accessKeyRefreshInterval = oldInterval }()

	VFS, secret, err := p.CallAccessKey("AKID", remoteAddr, false)
	require.NoError(t, err)
	require.NotNil(t, VFS)
	assert.Equal(t, "AKID-secret", secret)

	// Check the cached entry is returned on the next call
	VFS2, secret2, err := p.CallAccessKey("AKID", remoteAddr, false)
	require.NoError(t, err)
	assert.Same(t, VFS, VFS2)
	assert.Equal(t, secret, secret2)

	// Check a different access key ID gets a different backend
	VFS3, secret3, err := p.CallAccessKey("OTHER", remoteAddr, false)
	require.NoError(t, err)
	assert.NotSame(t, VFS, VFS3)
	assert.Equal(t, "OTHER-secret", secret3)

	// Check a refresh with an unchanged secret keeps the cached backend
	VFS4, secret4, err := p.CallAccessKey("AKID", remoteAddr, true)
	require.NoError(t, err)
	assert.Same(t, VFS, VFS4)
	assert.Equal(t, secret, secret4)

	// Check a refresh with a changed secret returns the new secret.
	// The VFS is the same object as vfs.New shares a live VFS for the
	// same backend and options, which keeps requests in flight under
	// the old secret working.
	t.Setenv("RCLONE_TEST_PROXY_SECRET_SUFFIX", "-rotated")
	entries := p.vfsCache.Entries()
	VFS5, secret5, err := p.CallAccessKey("AKID", remoteAddr, true)
	require.NoError(t, err)
	assert.Same(t, VFS, VFS5)
	assert.Equal(t, "AKID-rotated", secret5)
	// The old entry is retired rather than dropped
	assert.Equal(t, entries+1, p.vfsCache.Entries())

	// Check a proxy which doesn't return the secret is an error
	_, _, err = p.CallAccessKey("nosecret", remoteAddr, false)
	require.ErrorContains(t, err, "_secret_access_key not set")

	// Check a proxy which returns an empty secret is an error
	_, _, err = p.CallAccessKey("emptysecret", remoteAddr, false)
	require.ErrorContains(t, err, "_secret_access_key is empty")

	// Check refreshes are rate limited: with a long interval a
	// refresh returns the cached secret without running the proxy
	accessKeyRefreshInterval = time.Hour
	t.Setenv("RCLONE_TEST_PROXY_SECRET_SUFFIX", "-rotated-again")
	VFS6, secret6, err := p.CallAccessKey("AKID", remoteAddr, true)
	require.NoError(t, err)
	assert.Same(t, VFS5, VFS6)
	assert.Equal(t, "AKID-rotated", secret6)

	// And with no interval the proxy is run and the rotation seen
	accessKeyRefreshInterval = 0
	_, secret7, err := p.CallAccessKey("AKID", remoteAddr, true)
	require.NoError(t, err)
	assert.Equal(t, "AKID-rotated-again", secret7)

	// Check a cached entry is revalidated with the proxy once it is
	// old enough even without a refresh being asked for
	oldRevalidate := revalidateInterval
	defer func() { revalidateInterval = oldRevalidate }()
	t.Setenv("RCLONE_TEST_PROXY_REVOKED", "AKID")
	_, secret8, err := p.CallAccessKey("AKID", remoteAddr, false)
	require.NoError(t, err, "cached entry should still be trusted")
	assert.Equal(t, "AKID-rotated-again", secret8)
	revalidateInterval = 0
	_, _, err = p.CallAccessKey("AKID", remoteAddr, false)
	require.ErrorContains(t, err, "revoked")
}

// TestBusyVFSNotExpired checks a VFS which still has data to write
// isn't expired from the cache, and so shut down, until it is written.
func TestBusyVFSNotExpired(t *testing.T) {
	opt := Opt
	opt.AuthProxy = "go run ../servetest/proxy_code.go " + t.TempDir()
	p := New(context.Background(), &opt, &vfscommon.Opt)
	defer p.Shutdown()
	p.vfsCache.SetExpireDuration(time.Millisecond).SetExpireInterval(10 * time.Millisecond)

	VFS, _, err := p.Call("user", "pass", false, "192.0.2.1:1024")
	require.NoError(t, err)
	fh, err := VFS.Create("file.txt")
	require.NoError(t, err)

	assert.Never(t, func() bool {
		return p.vfsCache.Entries() == 0
	}, 250*time.Millisecond, 10*time.Millisecond, "VFS expired with a file open for write")
	assert.Equal(t, int32(1), VFS.Stats()["inUse"], "VFS shut down with a file open for write")

	require.NoError(t, fh.Close())
	assert.Eventually(t, func() bool {
		return p.vfsCache.Entries() == 0
	}, 10*time.Second, 10*time.Millisecond, "VFS not expired once it had nothing to write")
	assert.Equal(t, int32(0), VFS.Stats()["inUse"], "VFS not shut down once it had nothing to write")
}

// TestSimultaneousLogins checks logins with the same credentials which
// arrive together share one run of the proxy and one reference to the
// VFS, so the VFS is shut down when it expires from the cache.
func TestSimultaneousLogins(t *testing.T) {
	runLog := filepath.Join(t.TempDir(), "runs")
	t.Setenv("RCLONE_TEST_PROXY_RUN_LOG", runLog)
	opt := Opt
	opt.AuthProxy = "go run proxy_code.go"
	p := New(context.Background(), &opt, &vfscommon.Opt)
	defer p.Shutdown()

	var wg sync.WaitGroup
	VFSes := make([]*vfs.VFS, 4)
	for i := range VFSes {
		wg.Go(func() {
			var err error
			VFSes[i], _, err = p.Call("user", "pass", false, "192.0.2.1:1024")
			assert.NoError(t, err)
		})
	}
	wg.Wait()

	runs, err := os.ReadFile(runLog)
	require.NoError(t, err)
	assert.Equal(t, "user\n", string(runs), "proxy run more than once")
	for _, VFS := range VFSes {
		require.Same(t, VFSes[0], VFS)
	}
	assert.Equal(t, 1, p.vfsCache.Entries())
	assert.Equal(t, int32(1), VFSes[0].Stats()["inUse"], "VFS referenced more than once")
}

// TestRCRefusesAuthProxy checks the auth proxy, a program rclone runs,
// can't be set over the rc, e.g. in serve/start.
func TestRCRefusesAuthProxy(t *testing.T) {
	for _, in := range []rc.Params{
		{"proxyOpt": rc.Params{"AuthProxy": "sh"}},
		{"auth_proxy": "sh"},
	} {
		opt := Opt
		err := rc.ParseOptions(in, "proxyOpt", &opt)
		assert.ErrorContains(t, err, `"auth_proxy" runs a program`)
		assert.Equal(t, "", opt.AuthProxy)
	}
}

func readVFSFile(t *testing.T, VFS *vfs.VFS, path string) string {
	t.Helper()
	f, err := VFS.OpenFile(path, os.O_RDONLY, 0)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(f)
	require.NoError(t, err)
	return string(b)
}

func makeFilterTestTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"allow/a.txt":     "alpha",
		"allow/skip.bak":  "backup",
		"allow/sub/c.txt": strings.Repeat("c", 256),
		"deny/b.txt":      "beta",
		"top.secret":      "secret",
	}
	for rel, body := range files {
		full := filepath.Join(root, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0777))
		require.NoError(t, os.WriteFile(full, []byte(body), 0666))
	}
	return root
}

func TestConfigAndFilter(t *testing.T) {
	root := makeFilterTestTree(t)

	newTestProxy := func(ctx context.Context) *Proxy {
		opt := Opt
		opt.AuthProxy = "go run proxy_code.go " + root
		// --vfs-case-insensitive defaults to true on Windows and macOS which
		// would hide whether IgnoreCaseSync from _config reached the VFS
		vfsOpt := vfscommon.Opt
		vfsOpt.CaseInsensitive = false
		p := New(ctx, &opt, &vfsOpt)
		t.Cleanup(p.Shutdown)
		return p
	}

	t.Run("FilterRules", func(t *testing.T) {
		p := newTestProxy(context.Background())

		t.Setenv("RCLONE_TEST_PROXY_FILTER", `{"FilterRule":["- *.bak","+ allow/**","- **"]}`)
		VFS, _, err := p.Call("u-include", "pass", false, "192.0.2.1:1001")
		require.NoError(t, err)
		assert.Equal(t, "alpha", readVFSFile(t, VFS, "allow/a.txt"))
		_, err = VFS.Stat("allow/skip.bak")
		assert.Equal(t, vfs.ENOENT, err)
		_, err = VFS.Stat("deny/b.txt")
		assert.Equal(t, vfs.ENOENT, err)

		// IncludeRule + MinSize + IgnoreCase
		t.Setenv("RCLONE_TEST_PROXY_FILTER", `{"IncludeRule":["ALLOW/SUB/**"],"MinSize":"100B","IgnoreCase":true}`)
		VFS2, _, err := p.Call("u-rules", "pass", false, "192.0.2.1:1002")
		require.NoError(t, err)
		_, err = VFS2.Stat("allow/sub/c.txt")
		assert.NoError(t, err)
		_, err = VFS2.Stat("allow/a.txt")
		assert.Equal(t, vfs.ENOENT, err)
	})

	t.Run("ConfigReachesNewFsAndVFS", func(t *testing.T) {
		p := newTestProxy(context.Background())

		// IgnoreCaseSync is read by vfs.Dir.stat from the VFS context
		t.Setenv("RCLONE_TEST_PROXY_CONFIG", `{"IgnoreCaseSync":true}`)
		VFS, _, err := p.Call("u-vfs-cfg", "pass", false, "192.0.2.1:1003")
		require.NoError(t, err)
		node, err := VFS.Stat("ALLOW/A.TXT")
		require.NoError(t, err)
		assert.True(t, node.IsFile())

		// Links=true is read by local.NewFs via fs.GetConfig(ctx); combining it
		// with copy_links=true triggers local's mutual-exclusion check only if
		// userCtx reached cache.GetFn -> NewFs.
		raw, err := json.Marshal(map[string]any{
			"type":       "local",
			"_root":      root,
			"copy_links": "true",
			"_config":    map[string]any{"Links": true},
		})
		require.NoError(t, err)
		t.Setenv("RCLONE_TEST_PROXY_RAW_JSON", string(raw))
		_, _, err = p.Call("u-newfs-cfg", "pass", false, "192.0.2.1:1004")
		require.ErrorContains(t, err, "links")
	})

	t.Run("FlatBackendOptionNotHijackedByRC", func(t *testing.T) {
		// Backend "links" has the same name as fs.ConfigInfo.Links; ParseOptions
		// would consume it if passed the whole proxy output map.
		raw, err := json.Marshal(map[string]any{
			"type":       "local",
			"_root":      root,
			"copy_links": "true",
			"links":      "true",
		})
		require.NoError(t, err)
		t.Setenv("RCLONE_TEST_PROXY_RAW_JSON", string(raw))
		p := newTestProxy(context.Background())
		_, _, err = p.Call("u-flat", "pass", false, "192.0.2.1:1005")
		require.ErrorContains(t, err, "links")
	})

	t.Run("CallAccessKey", func(t *testing.T) {
		p := newTestProxy(context.Background())
		t.Setenv("RCLONE_TEST_PROXY_FILTER", `{"IncludeRule":["allow/**"]}`)
		t.Setenv("RCLONE_TEST_PROXY_CONFIG", `{"IgnoreCaseSync":true}`)

		VFS, secret, err := p.CallAccessKey("AKID-FILTER", "192.0.2.1:1006", false)
		require.NoError(t, err)
		assert.Equal(t, "AKID-FILTER-secret", secret)
		assert.Equal(t, "alpha", readVFSFile(t, VFS, "ALLOW/A.TXT"))
		_, err = VFS.Stat("deny/b.txt")
		assert.Equal(t, vfs.ENOENT, err)
	})

	t.Run("UserIsolationAndBaseCtxPreserved", func(t *testing.T) {
		baseOpt := filter.Opt
		baseOpt.ExcludeRule = []string{"*.secret"}
		baseFi, err := filter.NewFilter(&baseOpt)
		require.NoError(t, err)
		baseCtx := filter.ReplaceConfig(context.Background(), baseFi)
		baseCtx, baseCI := fs.AddConfig(baseCtx)
		baseCI.UserAgent = "base-agent"

		overrides, err := json.Marshal(map[string]any{
			"alice": map[string]any{
				"_filter": map[string]any{"IncludeRule": []string{"allow/**"}},
				"_config": map[string]any{"IgnoreCaseSync": true},
			},
			"bob": map[string]any{
				"_filter": map[string]any{"IncludeRule": []string{"deny/**"}},
			},
		})
		require.NoError(t, err)
		t.Setenv("RCLONE_TEST_PROXY_USER_OVERRIDES", string(overrides))

		p := newTestProxy(baseCtx)

		aliceVFS, _, err := p.Call("alice", "pw", false, "192.0.2.1:1007")
		require.NoError(t, err)
		bobVFS, _, err := p.Call("bob", "pw", false, "192.0.2.1:1008")
		require.NoError(t, err)
		carolVFS, _, err := p.Call("carol", "pw", false, "192.0.2.1:1009")
		require.NoError(t, err)

		// alice sees only allow/** and has IgnoreCaseSync
		_, err = aliceVFS.Stat("ALLOW/A.TXT")
		assert.NoError(t, err)
		_, err = aliceVFS.Stat("deny/b.txt")
		assert.Equal(t, vfs.ENOENT, err)

		// bob sees only deny/** and did not inherit alice's IgnoreCaseSync
		_, err = bobVFS.Stat("deny/b.txt")
		assert.NoError(t, err)
		_, err = bobVFS.Stat("DENY/B.TXT")
		assert.Equal(t, vfs.ENOENT, err)
		_, err = bobVFS.Stat("allow/a.txt")
		assert.Equal(t, vfs.ENOENT, err)

		// carol inherits baseCtx's *.secret filter without leaking alice/bob's rules
		_, err = carolVFS.Stat("allow/a.txt")
		assert.NoError(t, err)
		_, err = carolVFS.Stat("deny/b.txt")
		assert.NoError(t, err)
		_, err = carolVFS.Stat("top.secret")
		assert.Equal(t, vfs.ENOENT, err)

		// baseCtx itself is untouched
		assert.Same(t, baseFi, filter.GetConfig(baseCtx))
		assert.Equal(t, "base-agent", fs.GetConfig(baseCtx).UserAgent)
		assert.False(t, fs.GetConfig(baseCtx).IgnoreCaseSync)
	})

	t.Run("InvalidConfigAndFilter", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			raw  string
		}{
			{"filter_string", `{"type":"local","_root":` + `"` + root + `"` + `,"_filter":"not-an-object"}`},
			{"filter_null", `{"type":"local","_root":` + `"` + root + `"` + `,"_filter":null}`},
			{"filter_array", `{"type":"local","_root":` + `"` + root + `"` + `,"_filter":[]}`},
			{"filter_bad_field_type", `{"type":"local","_root":` + `"` + root + `"` + `,"_filter":{"IncludeRule":"not-a-slice"}}`},
			{"filter_bad_age", `{"type":"local","_root":` + `"` + root + `"` + `,"_filter":{"MinAge":"2h","MaxAge":"1h"}}`},
			{"config_string", `{"type":"local","_root":` + `"` + root + `"` + `,"_config":"bad"}`},
			{"config_bad_field_type", `{"type":"local","_root":` + `"` + root + `"` + `,"_config":{"Transfers":"not-an-int"}}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("RCLONE_TEST_PROXY_RAW_JSON", tc.raw)
				p := newTestProxy(context.Background())
				_, _, err := p.Call("bad-user", "pw", false, "192.0.2.1:1010")
				require.Error(t, err)
				assert.Equal(t, 0, p.vfsCache.Entries())
			})
		}
	})

	t.Run("ConcurrentLogins", func(t *testing.T) {
		overrides, err := json.Marshal(map[string]any{
			"alice": map[string]any{
				"_filter": map[string]any{"IncludeRule": []string{"allow/**"}},
				"_config": map[string]any{"IgnoreCaseSync": true},
			},
			"bob": map[string]any{
				"_filter": map[string]any{"IncludeRule": []string{"deny/**"}},
			},
		})
		require.NoError(t, err)
		t.Setenv("RCLONE_TEST_PROXY_USER_OVERRIDES", string(overrides))

		p := newTestProxy(context.Background())
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				v, _, err := p.Call("alice", "pw", false, "192.0.2.1:1020")
				if assert.NoError(t, err) {
					_, statErr := v.Stat("ALLOW/A.TXT")
					assert.NoError(t, statErr)
					_, denyErr := v.Stat("deny/b.txt")
					assert.Equal(t, vfs.ENOENT, denyErr)
				}
			})
			wg.Go(func() {
				v, _, err := p.Call("bob", "pw", false, "192.0.2.1:1021")
				if assert.NoError(t, err) {
					_, statErr := v.Stat("deny/b.txt")
					assert.NoError(t, statErr)
					_, denyErr := v.Stat("allow/a.txt")
					assert.Equal(t, vfs.ENOENT, denyErr)
				}
			})
			wg.Go(func() {
				v, _, err := p.Call("carol", "pw", false, "192.0.2.1:1022")
				if assert.NoError(t, err) {
					_, errA := v.Stat("allow/a.txt")
					assert.NoError(t, errA)
					_, errB := v.Stat("deny/b.txt")
					assert.NoError(t, errB)
				}
			})
			wg.Go(func() {
				v, _, err := p.CallAccessKey("alice", "192.0.2.1:1023", false)
				if assert.NoError(t, err) {
					_, statErr := v.Stat("ALLOW/A.TXT")
					assert.NoError(t, statErr)
					_, denyErr := v.Stat("deny/b.txt")
					assert.Equal(t, vfs.ENOENT, denyErr)
				}
			})
		}
		wg.Wait()
	})
}
