package bisync

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestLockfileBisyncRun(t *testing.T, lockContent string, maxLock fs.Duration) *bisyncRun {
	t.Helper()
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "test.lck")
	require.NoError(t, os.WriteFile(lockPath, []byte(lockContent), 0600))

	listing1 := filepath.Join(dir, "listing1")
	listing2 := filepath.Join(dir, "listing2")
	require.NoError(t, os.WriteFile(listing1, []byte(""), 0600))
	require.NoError(t, os.WriteFile(listing2, []byte(""), 0600))

	return &bisyncRun{
		lockFile: lockPath,
		opt:      &Options{MaxLock: maxLock},
		listing1: listing1,
		listing2: listing2,
	}
}

func TestLockfileIsExpired_UnreadableWithMaxLock(t *testing.T) {
	b := newTestLockfileBisyncRun(t, "not json!!!", fs.Duration(5*time.Minute))
	assert.True(t, b.lockFileIsExpired(), "unreadable lockfile with --max-lock set should be treated as expired")
}

func TestLockfileIsExpired_UnreadableWithoutMaxLock(t *testing.T) {
	b := newTestLockfileBisyncRun(t, "not json!!!", basicallyforever)
	assert.False(t, b.lockFileIsExpired(), "unreadable lockfile without --max-lock should not be treated as expired")
}

func newTestLockfileBisyncRunWithOpenError(t *testing.T, maxLock fs.Duration) *bisyncRun {
	t.Helper()
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "test.lck")
	if err := os.Symlink(filepath.Base(lockPath), lockPath); err != nil {
		t.Skipf("cannot create symlink for lockfile open-error test: %v", err)
	}

	listing1 := filepath.Join(dir, "listing1")
	listing2 := filepath.Join(dir, "listing2")
	require.NoError(t, os.WriteFile(listing1, []byte(""), 0600))
	require.NoError(t, os.WriteFile(listing2, []byte(""), 0600))

	return &bisyncRun{
		lockFile: lockPath,
		opt:      &Options{MaxLock: maxLock},
		listing1: listing1,
		listing2: listing2,
	}
}

func TestLockfileIsExpired_OpenError(t *testing.T) {
	t.Run("without max-lock", func(t *testing.T) {
		b := newTestLockfileBisyncRunWithOpenError(t, basicallyforever)
		assert.False(t, b.lockFileIsExpired(), "lockfile open error without --max-lock should not be treated as expired")
	})

	t.Run("with max-lock", func(t *testing.T) {
		b := newTestLockfileBisyncRunWithOpenError(t, fs.Duration(5*time.Minute))
		assert.True(t, b.lockFileIsExpired(), "lockfile open error with --max-lock should be treated as expired")
		assert.NoFileExists(t, b.listing1)
		assert.FileExists(t, b.listing1+"-err")
		assert.NoFileExists(t, b.listing2)
		assert.FileExists(t, b.listing2+"-err")
	})
}

func TestLockfileIsExpired_EmptyWithMaxLock(t *testing.T) {
	b := newTestLockfileBisyncRun(t, "", fs.Duration(5*time.Minute))
	assert.True(t, b.lockFileIsExpired(), "empty lockfile with --max-lock set should be treated as expired")
}

func TestLockfileIsExpired_EmptyWithoutMaxLock(t *testing.T) {
	b := newTestLockfileBisyncRun(t, "", basicallyforever)
	assert.False(t, b.lockFileIsExpired(), "empty lockfile without --max-lock should not be treated as expired")
}

func TestLockfileIsExpired_ValidExpired(t *testing.T) {
	data := struct {
		Session     string
		PID         string
		TimeRenewed time.Time
		TimeExpires time.Time
	}{
		Session:     "test",
		PID:         "12345",
		TimeRenewed: time.Now().Add(-10 * time.Minute),
		TimeExpires: time.Now().Add(-5 * time.Minute),
	}
	content, err := json.Marshal(data)
	require.NoError(t, err)

	b := newTestLockfileBisyncRun(t, string(content), fs.Duration(5*time.Minute))
	assert.True(t, b.lockFileIsExpired(), "valid lockfile with past expiry should be expired")
}

func TestLockfileIsExpired_ValidNotExpired(t *testing.T) {
	data := struct {
		Session     string
		PID         string
		TimeRenewed time.Time
		TimeExpires time.Time
	}{
		Session:     "test",
		PID:         "12345",
		TimeRenewed: time.Now(),
		TimeExpires: time.Now().Add(10 * time.Minute),
	}
	content, err := json.Marshal(data)
	require.NoError(t, err)

	b := newTestLockfileBisyncRun(t, string(content), fs.Duration(5*time.Minute))
	assert.False(t, b.lockFileIsExpired(), "valid lockfile with future expiry should not be expired")
}

func TestSetLockFileStatErrorIsNotPriorLock(t *testing.T) {
	b := &bisyncRun{
		basePath: filepath.Join(t.TempDir(), strings.Repeat("x", 300)),
		opt:      &Options{},
	}
	err := b.setLockFile()
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "prior lock file found")
}
