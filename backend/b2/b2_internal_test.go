package b2

import (
	"context"
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/b2/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/cache"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/fstest/fstests"
	"github.com/rclone/rclone/lib/bucket"
	"github.com/rclone/rclone/lib/random"
	"github.com/rclone/rclone/lib/version"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test b2 string encoding
// https://www.backblaze.com/docs/cloud-storage-native-api-string-encoding

var encodeTest = []struct {
	fullyEncoded     string
	minimallyEncoded string
	plainText        string
}{
	{fullyEncoded: "%20", minimallyEncoded: "+", plainText: " "},
	{fullyEncoded: "%21", minimallyEncoded: "!", plainText: "!"},
	{fullyEncoded: "%22", minimallyEncoded: "%22", plainText: "\""},
	{fullyEncoded: "%23", minimallyEncoded: "%23", plainText: "#"},
	{fullyEncoded: "%24", minimallyEncoded: "$", plainText: "$"},
	{fullyEncoded: "%25", minimallyEncoded: "%25", plainText: "%"},
	{fullyEncoded: "%26", minimallyEncoded: "%26", plainText: "&"},
	{fullyEncoded: "%27", minimallyEncoded: "'", plainText: "'"},
	{fullyEncoded: "%28", minimallyEncoded: "(", plainText: "("},
	{fullyEncoded: "%29", minimallyEncoded: ")", plainText: ")"},
	{fullyEncoded: "%2A", minimallyEncoded: "*", plainText: "*"},
	{fullyEncoded: "%2B", minimallyEncoded: "%2B", plainText: "+"},
	{fullyEncoded: "%2C", minimallyEncoded: "%2C", plainText: ","},
	{fullyEncoded: "%2D", minimallyEncoded: "-", plainText: "-"},
	{fullyEncoded: "%2E", minimallyEncoded: ".", plainText: "."},
	{fullyEncoded: "%2F", minimallyEncoded: "/", plainText: "/"},
	{fullyEncoded: "%30", minimallyEncoded: "0", plainText: "0"},
	{fullyEncoded: "%31", minimallyEncoded: "1", plainText: "1"},
	{fullyEncoded: "%32", minimallyEncoded: "2", plainText: "2"},
	{fullyEncoded: "%33", minimallyEncoded: "3", plainText: "3"},
	{fullyEncoded: "%34", minimallyEncoded: "4", plainText: "4"},
	{fullyEncoded: "%35", minimallyEncoded: "5", plainText: "5"},
	{fullyEncoded: "%36", minimallyEncoded: "6", plainText: "6"},
	{fullyEncoded: "%37", minimallyEncoded: "7", plainText: "7"},
	{fullyEncoded: "%38", minimallyEncoded: "8", plainText: "8"},
	{fullyEncoded: "%39", minimallyEncoded: "9", plainText: "9"},
	{fullyEncoded: "%3A", minimallyEncoded: ":", plainText: ":"},
	{fullyEncoded: "%3B", minimallyEncoded: ";", plainText: ";"},
	{fullyEncoded: "%3C", minimallyEncoded: "%3C", plainText: "<"},
	{fullyEncoded: "%3D", minimallyEncoded: "=", plainText: "="},
	{fullyEncoded: "%3E", minimallyEncoded: "%3E", plainText: ">"},
	{fullyEncoded: "%3F", minimallyEncoded: "%3F", plainText: "?"},
	{fullyEncoded: "%40", minimallyEncoded: "@", plainText: "@"},
	{fullyEncoded: "%41", minimallyEncoded: "A", plainText: "A"},
	{fullyEncoded: "%42", minimallyEncoded: "B", plainText: "B"},
	{fullyEncoded: "%43", minimallyEncoded: "C", plainText: "C"},
	{fullyEncoded: "%44", minimallyEncoded: "D", plainText: "D"},
	{fullyEncoded: "%45", minimallyEncoded: "E", plainText: "E"},
	{fullyEncoded: "%46", minimallyEncoded: "F", plainText: "F"},
	{fullyEncoded: "%47", minimallyEncoded: "G", plainText: "G"},
	{fullyEncoded: "%48", minimallyEncoded: "H", plainText: "H"},
	{fullyEncoded: "%49", minimallyEncoded: "I", plainText: "I"},
	{fullyEncoded: "%4A", minimallyEncoded: "J", plainText: "J"},
	{fullyEncoded: "%4B", minimallyEncoded: "K", plainText: "K"},
	{fullyEncoded: "%4C", minimallyEncoded: "L", plainText: "L"},
	{fullyEncoded: "%4D", minimallyEncoded: "M", plainText: "M"},
	{fullyEncoded: "%4E", minimallyEncoded: "N", plainText: "N"},
	{fullyEncoded: "%4F", minimallyEncoded: "O", plainText: "O"},
	{fullyEncoded: "%50", minimallyEncoded: "P", plainText: "P"},
	{fullyEncoded: "%51", minimallyEncoded: "Q", plainText: "Q"},
	{fullyEncoded: "%52", minimallyEncoded: "R", plainText: "R"},
	{fullyEncoded: "%53", minimallyEncoded: "S", plainText: "S"},
	{fullyEncoded: "%54", minimallyEncoded: "T", plainText: "T"},
	{fullyEncoded: "%55", minimallyEncoded: "U", plainText: "U"},
	{fullyEncoded: "%56", minimallyEncoded: "V", plainText: "V"},
	{fullyEncoded: "%57", minimallyEncoded: "W", plainText: "W"},
	{fullyEncoded: "%58", minimallyEncoded: "X", plainText: "X"},
	{fullyEncoded: "%59", minimallyEncoded: "Y", plainText: "Y"},
	{fullyEncoded: "%5A", minimallyEncoded: "Z", plainText: "Z"},
	{fullyEncoded: "%5B", minimallyEncoded: "%5B", plainText: "["},
	{fullyEncoded: "%5C", minimallyEncoded: "%5C", plainText: "\\"},
	{fullyEncoded: "%5D", minimallyEncoded: "%5D", plainText: "]"},
	{fullyEncoded: "%5E", minimallyEncoded: "%5E", plainText: "^"},
	{fullyEncoded: "%5F", minimallyEncoded: "_", plainText: "_"},
	{fullyEncoded: "%60", minimallyEncoded: "%60", plainText: "`"},
	{fullyEncoded: "%61", minimallyEncoded: "a", plainText: "a"},
	{fullyEncoded: "%62", minimallyEncoded: "b", plainText: "b"},
	{fullyEncoded: "%63", minimallyEncoded: "c", plainText: "c"},
	{fullyEncoded: "%64", minimallyEncoded: "d", plainText: "d"},
	{fullyEncoded: "%65", minimallyEncoded: "e", plainText: "e"},
	{fullyEncoded: "%66", minimallyEncoded: "f", plainText: "f"},
	{fullyEncoded: "%67", minimallyEncoded: "g", plainText: "g"},
	{fullyEncoded: "%68", minimallyEncoded: "h", plainText: "h"},
	{fullyEncoded: "%69", minimallyEncoded: "i", plainText: "i"},
	{fullyEncoded: "%6A", minimallyEncoded: "j", plainText: "j"},
	{fullyEncoded: "%6B", minimallyEncoded: "k", plainText: "k"},
	{fullyEncoded: "%6C", minimallyEncoded: "l", plainText: "l"},
	{fullyEncoded: "%6D", minimallyEncoded: "m", plainText: "m"},
	{fullyEncoded: "%6E", minimallyEncoded: "n", plainText: "n"},
	{fullyEncoded: "%6F", minimallyEncoded: "o", plainText: "o"},
	{fullyEncoded: "%70", minimallyEncoded: "p", plainText: "p"},
	{fullyEncoded: "%71", minimallyEncoded: "q", plainText: "q"},
	{fullyEncoded: "%72", minimallyEncoded: "r", plainText: "r"},
	{fullyEncoded: "%73", minimallyEncoded: "s", plainText: "s"},
	{fullyEncoded: "%74", minimallyEncoded: "t", plainText: "t"},
	{fullyEncoded: "%75", minimallyEncoded: "u", plainText: "u"},
	{fullyEncoded: "%76", minimallyEncoded: "v", plainText: "v"},
	{fullyEncoded: "%77", minimallyEncoded: "w", plainText: "w"},
	{fullyEncoded: "%78", minimallyEncoded: "x", plainText: "x"},
	{fullyEncoded: "%79", minimallyEncoded: "y", plainText: "y"},
	{fullyEncoded: "%7A", minimallyEncoded: "z", plainText: "z"},
	{fullyEncoded: "%7B", minimallyEncoded: "%7B", plainText: "{"},
	{fullyEncoded: "%7C", minimallyEncoded: "%7C", plainText: "|"},
	{fullyEncoded: "%7D", minimallyEncoded: "%7D", plainText: "}"},
	{fullyEncoded: "%7E", minimallyEncoded: "~", plainText: "~"},
	{fullyEncoded: "%7F", minimallyEncoded: "%7F", plainText: "\u007f"},
	{fullyEncoded: "%E8%87%AA%E7%94%B1", minimallyEncoded: "%E8%87%AA%E7%94%B1", plainText: "自由"},
	{fullyEncoded: "%F0%90%90%80", minimallyEncoded: "%F0%90%90%80", plainText: "𐐀"},
}

func TestUrlEncode(t *testing.T) {
	for _, test := range encodeTest {
		got := urlEncode(test.plainText)
		if got != test.minimallyEncoded && got != test.fullyEncoded {
			t.Errorf("urlEncode(%q) got %q wanted %q or %q", test.plainText, got, test.minimallyEncoded, test.fullyEncoded)
		}
	}
}

func TestTimeString(t *testing.T) {
	for _, test := range []struct {
		in   time.Time
		want string
	}{
		{fstest.Time("1970-01-01T00:00:00.000000000Z"), "0"},
		{fstest.Time("2001-02-03T04:05:10.123123123Z"), "981173110123"},
		{fstest.Time("2001-02-03T05:05:10.123123123+01:00"), "981173110123"},
	} {
		got := timeString(test.in)
		if test.want != got {
			t.Logf("%v: want %v got %v", test.in, test.want, got)
		}
	}

}

func TestParseTimeString(t *testing.T) {
	for _, test := range []struct {
		in        string
		want      time.Time
		wantError string
	}{
		{"0", fstest.Time("1970-01-01T00:00:00.000000000Z"), ""},
		{"981173110123", fstest.Time("2001-02-03T04:05:10.123000000Z"), ""},
		{"", time.Time{}, ""},
		{"potato", time.Time{}, `strconv.ParseInt: parsing "potato": invalid syntax`},
	} {
		o := Object{}
		err := o.parseTimeString(test.in)
		got := o.modTime
		var gotError string
		if err != nil {
			gotError = err.Error()
		}
		if test.want != got {
			t.Logf("%v: want %v got %v", test.in, test.want, got)
		}
		if test.wantError != gotError {
			t.Logf("%v: want error %v got error %v", test.in, test.wantError, gotError)
		}
	}

}

// Return a map of the headers in the options with keys stripped of the "x-bz-info-" prefix
func OpenOptionToMetaData(options []fs.OpenOption) map[string]string {
	var headers = make(map[string]string)
	for _, option := range options {
		k, v := option.Header()
		k = strings.ToLower(k)
		if strings.HasPrefix(k, headerPrefix) {
			headers[k[len(headerPrefix):]] = v
		}
	}

	return headers
}

func (f *Fs) internalTestMetadata(t *testing.T, size string, uploadCutoff string, chunkSize string) {
	what := fmt.Sprintf("Size%s/UploadCutoff%s/ChunkSize%s", size, uploadCutoff, chunkSize)
	t.Run(what, func(t *testing.T) {
		ctx := context.Background()

		ss := fs.SizeSuffix(0)
		err := ss.Set(size)
		require.NoError(t, err)
		original := random.String(int(ss))

		contents := fstest.Gz(t, original)
		mimeType := "text/html"

		if chunkSize != "" {
			ss := fs.SizeSuffix(0)
			err := ss.Set(chunkSize)
			require.NoError(t, err)
			_, err = f.SetUploadChunkSize(ss)
			require.NoError(t, err)
		}

		if uploadCutoff != "" {
			ss := fs.SizeSuffix(0)
			err := ss.Set(uploadCutoff)
			require.NoError(t, err)
			_, err = f.SetUploadCutoff(ss)
			require.NoError(t, err)
		}

		item := fstest.NewItem("test-metadata", contents, fstest.Time("2001-05-06T04:05:06.499Z"))
		btime := time.Now()
		metadata := fs.Metadata{
			// Just mtime for now - limit to milliseconds since x-bz-info-src_last_modified_millis can't support any

			"mtime": "2009-05-06T04:05:06.499Z",
		}

		// Need to specify HTTP options with the header prefix since they are passed as-is
		options := []fs.OpenOption{
			&fs.HTTPOption{Key: "X-Bz-Info-a", Value: "1"},
			&fs.HTTPOption{Key: "X-Bz-Info-b", Value: "2"},
		}

		obj := fstests.PutTestContentsMetadata(ctx, t, f, &item, true, contents, true, mimeType, metadata, options...)
		defer func() {
			assert.NoError(t, obj.Remove(ctx))
		}()
		o := obj.(*Object)
		gotMetadata, err := o.getMetaData(ctx)
		require.NoError(t, err)

		// X-Bz-Info-a & X-Bz-Info-b
		optMetadata := OpenOptionToMetaData(options)
		for k, v := range optMetadata {
			got := gotMetadata.Info[k]
			assert.Equal(t, v, got, k)
		}

		assert.Equal(t, mimeType, gotMetadata.ContentType, "Content-Type")

		// Modification time from the x-bz-info-src_last_modified_millis header
		var mtime api.Timestamp
		err = mtime.UnmarshalJSON([]byte(gotMetadata.Info[timeKey]))
		if err != nil {
			fs.Debugf(o, "Bad "+timeHeader+" header: %v", err)
		}
		assert.Equal(t, item.ModTime, time.Time(mtime), "Modification time")

		// Upload time
		gotBtime := time.Time(gotMetadata.UploadTimestamp)
		dt := gotBtime.Sub(btime)
		assert.True(t, dt < time.Minute && dt > -time.Minute, fmt.Sprintf("btime more than 1 minute out want %v got %v delta %v", btime, gotBtime, dt))

		t.Run("GzipEncoding", func(t *testing.T) {
			// Test that the gzipped file we uploaded can be
			// downloaded
			checkDownload := func(wantContents string, wantSize int64, wantHash string) {
				gotContents := fstests.ReadObject(ctx, t, o, -1)
				assert.Equal(t, wantContents, gotContents)
				assert.Equal(t, wantSize, o.Size())
				gotHash, err := o.Hash(ctx, hash.SHA1)
				require.NoError(t, err)
				assert.Equal(t, wantHash, gotHash)
			}

			t.Run("NoDecompress", func(t *testing.T) {
				checkDownload(contents, int64(len(contents)), sha1Sum(t, contents))
			})
		})
	})
}

func (f *Fs) InternalTestMetadata(t *testing.T) {
	// 1 kB regular file
	f.internalTestMetadata(t, "1kiB", "", "")

	// 10 MiB large file
	f.internalTestMetadata(t, "10MiB", "6MiB", "6MiB")
}

func sha1Sum(t *testing.T, s string) string {
	hash := sha1.Sum([]byte(s))
	return fmt.Sprintf("%x", hash)
}

// This is adapted from the s3 equivalent.
func (f *Fs) InternalTestVersions(t *testing.T) {
	ctx := context.Background()

	// Small pause to make the LastModified different since AWS
	// only seems to track them to 1 second granularity
	time.Sleep(2 * time.Second)

	// Create an object
	const dirName = "versions"
	const fileName = dirName + "/" + "test-versions.txt"
	contents := random.String(100)
	item := fstest.NewItem(fileName, contents, fstest.Time("2001-05-06T04:05:06.499999999Z"))
	obj := fstests.PutTestContents(ctx, t, f, &item, contents, true)
	defer func() {
		assert.NoError(t, obj.Remove(ctx))
	}()
	objMetadata, err := obj.(*Object).getMetaData(ctx)
	require.NoError(t, err)

	// Small pause
	time.Sleep(2 * time.Second)

	// Remove it
	assert.NoError(t, obj.Remove(ctx))

	// Small pause to make the LastModified different since AWS only seems to track them to 1 second granularity
	time.Sleep(2 * time.Second)

	// And create it with different size and contents
	newContents := random.String(101)
	newItem := fstest.NewItem(fileName, newContents, fstest.Time("2002-05-06T04:05:06.499999999Z"))
	newObj := fstests.PutTestContents(ctx, t, f, &newItem, newContents, true)
	newObjMetadata, err := newObj.(*Object).getMetaData(ctx)
	require.NoError(t, err)

	t.Run("Versions", func(t *testing.T) {
		// Set --b2-versions for this test
		f.opt.Versions = true
		defer func() {
			f.opt.Versions = false
		}()

		// Read the contents
		entries, err := f.List(ctx, dirName)
		require.NoError(t, err)
		tests := 0
		var fileNameVersion string
		for _, entry := range entries {
			t.Log(entry)
			remote := entry.Remote()
			if remote == fileName {
				t.Run("ReadCurrent", func(t *testing.T) {
					assert.Equal(t, newContents, fstests.ReadObject(ctx, t, entry.(fs.Object), -1))
				})
				tests++
			} else if versionTime, p := version.Remove(remote); !versionTime.IsZero() && p == fileName {
				t.Run("ReadVersion", func(t *testing.T) {
					assert.Equal(t, contents, fstests.ReadObject(ctx, t, entry.(fs.Object), -1))
				})
				assert.WithinDuration(t, time.Time(objMetadata.UploadTimestamp), versionTime, time.Second, "object time must be with 1 second of version time")
				fileNameVersion = remote
				tests++
			}
		}
		assert.Equal(t, 2, tests, "object missing from listing")

		// Check we can read the object with a version suffix
		t.Run("NewObject", func(t *testing.T) {
			o, err := f.NewObject(ctx, fileNameVersion)
			require.NoError(t, err)
			require.NotNil(t, o)
			assert.Equal(t, int64(100), o.Size(), o.Remote())
		})

		// Check we can make a NewFs from that object with a version suffix
		t.Run("NewFs", func(t *testing.T) {
			newPath := bucket.Join(fs.ConfigStringFull(f), fileNameVersion)
			// Make sure --b2-versions is set in the config of the new remote
			fs.Debugf(nil, "oldPath = %q", newPath)
			lastColon := strings.LastIndex(newPath, ":")
			require.True(t, lastColon >= 0)
			newPath = newPath[:lastColon] + ",versions" + newPath[lastColon:]
			fs.Debugf(nil, "newPath = %q", newPath)
			fNew, err := cache.Get(ctx, newPath)
			// This should return pointing to a file
			require.Equal(t, fs.ErrorIsFile, err)
			require.NotNil(t, fNew)
			// With the directory above
			assert.Equal(t, dirName, path.Base(fs.ConfigStringFull(fNew)))
		})
	})

	t.Run("VersionAt", func(t *testing.T) {
		// We set --b2-version-at for this test so make sure we reset it at the end
		defer func() {
			f.opt.VersionAt = fs.Time{}
		}()

		var (
			firstObjectTime  = time.Time(objMetadata.UploadTimestamp)
			secondObjectTime = time.Time(newObjMetadata.UploadTimestamp)
		)

		for _, test := range []struct {
			what     string
			at       time.Time
			want     []fstest.Item
			wantErr  error
			wantSize int64
		}{
			{
				what:    "Before",
				at:      firstObjectTime.Add(-time.Second),
				want:    fstests.InternalTestFiles,
				wantErr: fs.ErrorObjectNotFound,
			},
			{
				what:     "AfterOne",
				at:       firstObjectTime.Add(time.Second),
				want:     append([]fstest.Item{item}, fstests.InternalTestFiles...),
				wantSize: 100,
			},
			{
				what:    "AfterDelete",
				at:      secondObjectTime.Add(-time.Second),
				want:    fstests.InternalTestFiles,
				wantErr: fs.ErrorObjectNotFound,
			},
			{
				what:     "AfterTwo",
				at:       secondObjectTime.Add(time.Second),
				want:     append([]fstest.Item{newItem}, fstests.InternalTestFiles...),
				wantSize: 101,
			},
		} {
			t.Run(test.what, func(t *testing.T) {
				f.opt.VersionAt = fs.Time(test.at)
				t.Run("List", func(t *testing.T) {
					fstest.CheckListing(t, f, test.want)
				})

				t.Run("NewObject", func(t *testing.T) {
					gotObj, gotErr := f.NewObject(ctx, fileName)
					assert.Equal(t, test.wantErr, gotErr)
					if gotErr == nil {
						assert.Equal(t, test.wantSize, gotObj.Size())
					}
				})
			})
		}
	})

	t.Run("Cleanup", func(t *testing.T) {
		t.Run("DryRun", func(t *testing.T) {
			f.opt.Versions = true
			defer func() {
				f.opt.Versions = false
			}()
			// Listing should be unchanged after dry run
			before := listAllFiles(ctx, t, f, dirName)
			ctx, ci := fs.AddConfig(ctx)
			ci.DryRun = true
			require.NoError(t, f.cleanUp(ctx, true, false, 0))
			after := listAllFiles(ctx, t, f, dirName)
			assert.Equal(t, before, after)
		})

		t.Run("RealThing", func(t *testing.T) {
			f.opt.Versions = true
			defer func() {
				f.opt.Versions = false
			}()
			// Listing should reflect current state after cleanup
			require.NoError(t, f.cleanUp(ctx, true, false, 0))
			items := append([]fstest.Item{newItem}, fstests.InternalTestFiles...)
			fstest.CheckListing(t, f, items)
		})
	})

	// Purge gets tested later
}

func (f *Fs) InternalTestCleanupUnfinished(t *testing.T) {
	ctx := context.Background()

	// B2CleanupHidden tests cleaning up hidden files
	t.Run("CleanupUnfinished", func(t *testing.T) {
		dirName := "unfinished"
		fileCount := 5
		expectedFiles := []string{}
		for i := 1; i < fileCount; i++ {
			fileName := fmt.Sprintf("%s/unfinished-%d", dirName, i)
			expectedFiles = append(expectedFiles, fileName)
			obj := &Object{
				fs:     f,
				remote: fileName,
			}
			objInfo := object.NewStaticObjectInfo(fileName, fstest.Time("2002-02-03T04:05:06.499999999Z"), -1, true, nil, nil)
			_, err := f.newLargeUpload(ctx, obj, nil, objInfo, f.opt.ChunkSize, false, nil)
			require.NoError(t, err)
		}
		checkListing(ctx, t, f, dirName, expectedFiles)

		t.Run("DryRun", func(t *testing.T) {
			// Listing should not change after dry run
			ctx, ci := fs.AddConfig(ctx)
			ci.DryRun = true
			require.NoError(t, f.cleanUp(ctx, false, true, 0))
			checkListing(ctx, t, f, dirName, expectedFiles)
		})

		t.Run("RealThing", func(t *testing.T) {
			// Listing should be empty after real cleanup
			require.NoError(t, f.cleanUp(ctx, false, true, 0))
			checkListing(ctx, t, f, dirName, []string{})
		})
	})
}

func listAllFiles(ctx context.Context, t *testing.T, f *Fs, dirName string) []string {
	bucket, directory := f.split(dirName)
	foundFiles := []string{}
	require.NoError(t, f.list(ctx, bucket, directory, "", false, true, 0, true, false, func(remote string, object *api.File, isDirectory bool) error {
		if !isDirectory {
			foundFiles = append(foundFiles, object.Name)
		}
		return nil
	}))
	sort.Strings(foundFiles)
	return foundFiles
}

func checkListing(ctx context.Context, t *testing.T, f *Fs, dirName string, expectedFiles []string) {
	foundFiles := listAllFiles(ctx, t, f, dirName)
	sort.Strings(expectedFiles)
	assert.Equal(t, expectedFiles, foundFiles)
}

func (f *Fs) InternalTestLifecycleRules(t *testing.T) {
	ctx := context.Background()

	opt := map[string]string{}

	t.Run("InitState", func(t *testing.T) {
		// There should be no lifecycle rules at the outset
		lifecycleRulesIf, err := f.lifecycleCommand(ctx, "lifecycle", nil, opt)
		lifecycleRules := lifecycleRulesIf.([]api.LifecycleRule)
		require.NoError(t, err)
		assert.Equal(t, 0, len(lifecycleRules))
	})

	t.Run("DryRun", func(t *testing.T) {
		// There should still be no lifecycle rules after each dry run operation
		ctx, ci := fs.AddConfig(ctx)
		ci.DryRun = true

		opt["daysFromHidingToDeleting"] = "30"
		lifecycleRulesIf, err := f.lifecycleCommand(ctx, "lifecycle", nil, opt)
		lifecycleRules := lifecycleRulesIf.([]api.LifecycleRule)
		require.NoError(t, err)
		assert.Equal(t, 0, len(lifecycleRules))

		delete(opt, "daysFromHidingToDeleting")
		opt["daysFromUploadingToHiding"] = "40"
		lifecycleRulesIf, err = f.lifecycleCommand(ctx, "lifecycle", nil, opt)
		lifecycleRules = lifecycleRulesIf.([]api.LifecycleRule)
		require.NoError(t, err)
		assert.Equal(t, 0, len(lifecycleRules))

		opt["daysFromHidingToDeleting"] = "30"
		lifecycleRulesIf, err = f.lifecycleCommand(ctx, "lifecycle", nil, opt)
		lifecycleRules = lifecycleRulesIf.([]api.LifecycleRule)
		require.NoError(t, err)
		assert.Equal(t, 0, len(lifecycleRules))
	})

	t.Run("RealThing", func(t *testing.T) {
		opt["daysFromHidingToDeleting"] = "30"
		lifecycleRulesIf, err := f.lifecycleCommand(ctx, "lifecycle", nil, opt)
		lifecycleRules := lifecycleRulesIf.([]api.LifecycleRule)
		require.NoError(t, err)
		assert.Equal(t, 1, len(lifecycleRules))
		assert.Equal(t, 30, *lifecycleRules[0].DaysFromHidingToDeleting)

		delete(opt, "daysFromHidingToDeleting")
		opt["daysFromUploadingToHiding"] = "40"
		lifecycleRulesIf, err = f.lifecycleCommand(ctx, "lifecycle", nil, opt)
		lifecycleRules = lifecycleRulesIf.([]api.LifecycleRule)
		require.NoError(t, err)
		assert.Equal(t, 1, len(lifecycleRules))
		assert.Equal(t, 40, *lifecycleRules[0].DaysFromUploadingToHiding)

		opt["daysFromHidingToDeleting"] = "30"
		lifecycleRulesIf, err = f.lifecycleCommand(ctx, "lifecycle", nil, opt)
		lifecycleRules = lifecycleRulesIf.([]api.LifecycleRule)
		require.NoError(t, err)
		assert.Equal(t, 1, len(lifecycleRules))
		assert.Equal(t, 30, *lifecycleRules[0].DaysFromHidingToDeleting)
		assert.Equal(t, 40, *lifecycleRules[0].DaysFromUploadingToHiding)
	})
}

// -run TestIntegration/FsMkdir/FsPutFiles/Internal
func (f *Fs) InternalTest(t *testing.T) {
	t.Run("Metadata", f.InternalTestMetadata)
	t.Run("Versions", f.InternalTestVersions)
	t.Run("CleanupUnfinished", f.InternalTestCleanupUnfinished)
	t.Run("LifecycleRules", f.InternalTestLifecycleRules)
}

var _ fstests.InternalTester = (*Fs)(nil)

// redirectTestHeaders is a deliberately literal copy of
// redirectSecretHeaders so that a header dropped from the production
// list fails TestRedirectSecretHeaders rather than silently losing
// test coverage.
var redirectTestHeaders = map[string]string{
	"Authorization": "secret-token",
	"X-Bz-Server-Side-Encryption-Customer-Algorithm": "AES256",
	"X-Bz-Server-Side-Encryption-Customer-Key":       "secret-key",
	"X-Bz-Server-Side-Encryption-Customer-Key-Md5":   "secret-md5",
}

func TestRedirectSecretHeaders(t *testing.T) {
	want := make([]string, 0, len(redirectTestHeaders))
	for header := range redirectTestHeaders {
		want = append(want, header)
	}
	sort.Strings(want)
	got := append([]string(nil), redirectSecretHeaders...)
	sort.Strings(got)
	assert.Equal(t, want, got)
}

// redirectTestRequest makes a GET request to rawURL carrying the
// secret headers plus a harmless marker header.
func redirectTestRequest(t *testing.T, rawURL string) *http.Request {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, rawURL, nil)
	require.NoError(t, err)
	for header, value := range redirectTestHeaders {
		req.Header.Set(header, value)
	}
	req.Header.Set("X-Bz-Test-Mode", "marker")
	return req
}

func TestClientStripsSecretHeadersOnCrossHostRedirect(t *testing.T) {
	client := newClient(context.Background())

	redirectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for header := range redirectTestHeaders {
			assert.Empty(t, r.Header.Get(header), "%s should have been stripped", header)
		}
		assert.Equal(t, "marker", r.Header.Get("X-Bz-Test-Mode"))
		w.WriteHeader(http.StatusOK)
	}))
	defer redirectServer.Close()

	initialServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectServer.URL, http.StatusTemporaryRedirect)
	}))
	defer initialServer.Close()

	resp, err := client.Do(redirectTestRequest(t, initialServer.URL))
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.NoError(t, resp.Body.Close())
}

type fakeB2Server struct {
	t           *testing.T
	srv         *httptest.Server
	mu          sync.Mutex
	files       []api.File // stored unsorted; sorted on read as (Name ASC, UploadTimestamp DESC)
	deletedIDs  []string
	hiddenNames []string
	failDelete  map[string]api.Error
	listPageLim int
}

func newFakeB2Server(t *testing.T, initial []api.File) *fakeB2Server {
	t.Helper()
	fb := &fakeB2Server{
		t:          t,
		files:      append([]api.File(nil), initial...),
		failDelete: make(map[string]api.Error),
	}
	fb.srv = httptest.NewServer(http.HandlerFunc(fb.handle))
	t.Cleanup(fb.srv.Close)
	return fb
}

func (fb *fakeB2Server) sortedFilesLocked() []api.File {
	out := append([]api.File(nil), fb.files...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return time.Time(out[i].UploadTimestamp).After(time.Time(out[j].UploadTimestamp))
	})
	return out
}

func (fb *fakeB2Server) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	assert.NoError(fb.t, json.NewEncoder(w).Encode(v))
}

func (fb *fakeB2Server) handle(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/b2api/v4/b2_authorize_account":
		var resp api.AuthorizeAccountResponse
		resp.AccountID = "acc1"
		resp.AuthorizationToken = "tok1"
		resp.APIs.Storage.APIURL = fb.srv.URL
		resp.APIs.Storage.DownloadURL = fb.srv.URL
		resp.APIs.Storage.AbsoluteMinimumPartSize = int(minChunkSize)
		resp.APIs.Storage.RecommendedPartSize = int(defaultChunkSize)
		resp.APIs.Storage.Allowed.Capabilities = []string{"listBuckets", "listFiles", "readFiles", "writeFiles", "deleteFiles"}
		fb.writeJSON(w, http.StatusOK, resp)

	case "/b2api/v1/b2_list_buckets":
		fb.writeJSON(w, http.StatusOK, api.ListBucketsResponse{
			Buckets: []api.Bucket{{
				ID:        "bucket1",
				AccountID: "acc1",
				Name:      "testbucket",
				Type:      "allPrivate",
			}},
		})

	case "/b2api/v1/b2_list_file_names", "/b2api/v1/b2_list_file_versions":
		var req api.ListFileNamesRequest
		require.NoError(fb.t, json.NewDecoder(r.Body).Decode(&req))
		versionsMode := r.URL.Path == "/b2api/v1/b2_list_file_versions"

		fb.mu.Lock()
		all := fb.sortedFilesLocked()
		fb.mu.Unlock()

		var filtered []api.File
		if versionsMode {
			for _, f := range all {
				if req.Prefix != "" && !strings.HasPrefix(f.Name, req.Prefix) {
					continue
				}
				if req.StartFileName != "" {
					if f.Name < req.StartFileName {
						continue
					}
					if f.Name == req.StartFileName && req.StartFileID != "" && f.ID != req.StartFileID {
						// Advance until StartFileID is reached on the first matching entry.
						found := false
						for _, cand := range filtered {
							if cand.Name == req.StartFileName {
								found = true
								break
							}
						}
						if !found {
							continue
						}
					}
				}
				filtered = append(filtered, f)
			}
		} else {
			// b2_list_file_names returns only the latest non-"start" version per name if it is "upload".
			seen := make(map[string]bool)
			for _, f := range all {
				if f.Action == "start" {
					continue
				}
				if seen[f.Name] {
					continue
				}
				seen[f.Name] = true
				if f.Action != "upload" {
					continue
				}
				if req.Prefix != "" && !strings.HasPrefix(f.Name, req.Prefix) {
					continue
				}
				if req.StartFileName != "" && f.Name < req.StartFileName {
					continue
				}
				if req.Delimiter != "" {
					rest := strings.TrimPrefix(f.Name, req.Prefix)
					if idx := strings.Index(rest, req.Delimiter); idx >= 0 {
						folder := req.Prefix + rest[:idx+len(req.Delimiter)]
						if seen[folder] {
							continue
						}
						seen[folder] = true
						filtered = append(filtered, api.File{Name: folder, Action: "folder"})
						continue
					}
				}
				filtered = append(filtered, f)
			}
		}

		maxCount := req.MaxFileCount
		if maxCount <= 0 {
			maxCount = 1000
		}
		if fb.listPageLim > 0 && fb.listPageLim < maxCount {
			maxCount = fb.listPageLim
		}

		var resp api.ListFileNamesResponse
		if len(filtered) > maxCount {
			resp.Files = filtered[:maxCount]
			nextName := filtered[maxCount].Name
			nextID := filtered[maxCount].ID
			resp.NextFileName = &nextName
			resp.NextFileID = &nextID
		} else {
			resp.Files = filtered
		}
		fb.writeJSON(w, http.StatusOK, resp)

	case "/b2api/v1/b2_delete_file_version":
		var req api.DeleteFileRequest
		require.NoError(fb.t, json.NewDecoder(r.Body).Decode(&req))

		fb.mu.Lock()
		defer fb.mu.Unlock()
		if apiErr, ok := fb.failDelete[req.ID]; ok {
			fb.writeJSON(w, apiErr.Status, apiErr)
			return
		}
		idx := slices.IndexFunc(fb.files, func(f api.File) bool {
			return f.ID == req.ID && f.Name == req.Name
		})
		if idx < 0 {
			fb.writeJSON(w, http.StatusBadRequest, api.Error{
				Status:  http.StatusBadRequest,
				Code:    "file_not_present",
				Message: "File not present",
			})
			return
		}
		deleted := fb.files[idx]
		fb.files = slices.Delete(fb.files, idx, idx+1)
		fb.deletedIDs = append(fb.deletedIDs, req.ID)
		fb.writeJSON(w, http.StatusOK, &deleted)

	case "/b2api/v1/b2_hide_file":
		var req api.HideFileRequest
		require.NoError(fb.t, json.NewDecoder(r.Body).Decode(&req))

		fb.mu.Lock()
		defer fb.mu.Unlock()
		hide := api.File{
			ID:              "hide-" + strconv.Itoa(len(fb.hiddenNames)+1),
			Name:            req.Name,
			Action:          "hide",
			UploadTimestamp: api.Timestamp(time.Now().UTC()),
		}
		fb.files = append(fb.files, hide)
		fb.hiddenNames = append(fb.hiddenNames, req.Name)
		fb.writeJSON(w, http.StatusOK, &hide)

	default:
		if strings.HasPrefix(r.URL.Path, "/file/testbucket/") {
			name := strings.TrimPrefix(r.URL.Path, "/file/testbucket/")
			fb.mu.Lock()
			all := fb.sortedFilesLocked()
			fb.mu.Unlock()

			var found *api.File
			for i := range all {
				if all[i].Name != name || all[i].Action == "start" {
					continue
				}
				if all[i].Action == "upload" {
					found = &all[i]
				}
				break
			}
			if found == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set(idHeader, found.ID)
			w.Header().Set(nameHeader, found.Name)
			w.Header().Set(sha1Header, found.SHA1)
			w.Header().Set(timestampHeader, strconv.FormatInt(time.Time(found.UploadTimestamp).UnixMilli(), 10))
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Length", strconv.FormatInt(found.Size, 10))
			w.WriteHeader(http.StatusOK)
			return
		}
		fb.t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
	}
}

func newTestB2Fs(t *testing.T, endpoint, root string, extra configmap.Simple) *Fs {
	t.Helper()
	m := configmap.Simple{
		"account":       "acc1",
		"key":           "key1",
		"endpoint":      endpoint,
		"chunk_size":    defaultChunkSize.String(),
		"upload_cutoff": defaultUploadCutoff.String(),
		"copy_cutoff":   largeFileCopyCutoff.String(),
	}
	for k, v := range extra {
		m[k] = v
	}
	f, err := NewFs(context.Background(), "testb2", root, m)
	require.NoError(t, err)
	return f.(*Fs)
}

func TestHardDeleteRemovesAllVersions(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	seedFiles := []api.File{
		{ID: "v3", Name: "dir/target.txt", Action: "upload", Size: 30, UploadTimestamp: api.Timestamp(t0.Add(3 * time.Minute)), SHA1: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{ID: "v2", Name: "dir/target.txt", Action: "upload", Size: 20, UploadTimestamp: api.Timestamp(t0.Add(2 * time.Minute)), SHA1: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
		{ID: "v1-hide", Name: "dir/target.txt", Action: "hide", Size: 0, UploadTimestamp: api.Timestamp(t0.Add(time.Minute))},
		{ID: "v1", Name: "dir/target.txt", Action: "upload", Size: 10, UploadTimestamp: api.Timestamp(t0), SHA1: "cccccccccccccccccccccccccccccccccccccccc"},
		{ID: "v-start", Name: "dir/target.txt", Action: "start", Size: 0, UploadTimestamp: api.Timestamp(t0.Add(4 * time.Minute))},
		{ID: "sib-bak", Name: "dir/target.txt.bak", Action: "upload", Size: 5, UploadTimestamp: api.Timestamp(t0), SHA1: "dddddddddddddddddddddddddddddddddddddddd"},
		{ID: "sib-sub", Name: "dir/target.txt/nested.txt", Action: "upload", Size: 6, UploadTimestamp: api.Timestamp(t0), SHA1: "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"},
	}

	t.Run("HardDeleteAllVersionsAcrossPages", func(t *testing.T) {
		fb := newFakeB2Server(t, seedFiles)
		fb.listPageLim = 2 // force multi-page b2_list_file_versions traversal
		f := newTestB2Fs(t, fb.srv.URL, "testbucket", configmap.Simple{"hard_delete": "true"})

		obj, err := f.NewObject(ctx, "dir/target.txt")
		require.NoError(t, err)
		require.NoError(t, obj.Remove(ctx))

		// Oldest completed/hide versions must be deleted before the current version,
		// while unfinished large uploads and prefix-sharing siblings stay untouched.
		assert.Equal(t, []string{"v1", "v1-hide", "v2", "v3"}, fb.deletedIDs)
		assert.Empty(t, fb.hiddenNames)

		_, err = f.NewObject(ctx, "dir/target.txt")
		assert.ErrorIs(t, err, fs.ErrorObjectNotFound)

		entries, err := f.List(ctx, "dir")
		require.NoError(t, err)
		var remotes []string
		for _, e := range entries {
			remotes = append(remotes, e.Remote())
		}
		assert.Equal(t, []string{"dir/target.txt.bak", "dir/target.txt"}, remotes)
		for _, e := range entries {
			if e.Remote() == "dir/target.txt" {
				_, isDir := e.(fs.Directory)
				assert.True(t, isDir, "only the directory dir/target.txt should remain, not the deleted file")
			}
		}

		// Verify remaining server state keeps start marker and siblings intact.
		var remainingIDs []string
		for _, file := range fb.files {
			remainingIDs = append(remainingIDs, file.ID)
		}
		assert.ElementsMatch(t, []string{"v-start", "sib-bak", "sib-sub"}, remainingIDs)
	})

	t.Run("SoftDeleteStillHidesFile", func(t *testing.T) {
		fb := newFakeB2Server(t, seedFiles)
		f := newTestB2Fs(t, fb.srv.URL, "testbucket", configmap.Simple{"hard_delete": "false"})

		obj, err := f.NewObject(ctx, "dir/target.txt")
		require.NoError(t, err)
		require.NoError(t, obj.Remove(ctx))

		assert.Empty(t, fb.deletedIDs)
		assert.Equal(t, []string{"dir/target.txt"}, fb.hiddenNames)

		_, err = f.NewObject(ctx, "dir/target.txt")
		assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
	})

	t.Run("HardDeleteWithVersionsDeletesOnlyTargetedOldVersion", func(t *testing.T) {
		fb := newFakeB2Server(t, seedFiles)
		f := newTestB2Fs(t, fb.srv.URL, "testbucket", configmap.Simple{
			"hard_delete": "true",
			"versions":    "true",
		})

		entries, err := f.List(ctx, "dir")
		require.NoError(t, err)

		var oldObj fs.Object
		wantVersionName := api.Timestamp(t0.Add(2 * time.Minute)).AddVersion("dir/target.txt")
		for _, e := range entries {
			if e.Remote() == wantVersionName {
				oldObj = e.(fs.Object)
				break
			}
		}
		require.NotNil(t, oldObj)
		require.NoError(t, oldObj.Remove(ctx))

		assert.Equal(t, []string{"v2"}, fb.deletedIDs)
		cur, err := f.NewObject(ctx, "dir/target.txt")
		require.NoError(t, err)
		assert.Equal(t, int64(30), cur.Size())
	})

	t.Run("HardDeleteAbortsBeforeCurrentOnOldVersionError", func(t *testing.T) {
		fb := newFakeB2Server(t, seedFiles)
		fb.failDelete["v1"] = api.Error{
			Status:  http.StatusForbidden,
			Code:    "unauthorized",
			Message: "forbidden",
		}
		f := newTestB2Fs(t, fb.srv.URL, "testbucket", configmap.Simple{"hard_delete": "true"})

		obj, err := f.NewObject(ctx, "dir/target.txt")
		require.NoError(t, err)
		err = obj.Remove(ctx)
		require.Error(t, err)

		// Current version v3 must still be active when deleting an older version fails.
		assert.Empty(t, fb.deletedIDs)
		cur, err := f.NewObject(ctx, "dir/target.txt")
		require.NoError(t, err)
		assert.Equal(t, int64(30), cur.Size())
	})

	t.Run("HardDeleteFallbackWhenVersionsListEmpty", func(t *testing.T) {
		fb := newFakeB2Server(t, []api.File{
			{ID: "v1", Name: "dir/target.txt", Action: "upload", Size: 10, UploadTimestamp: api.Timestamp(t0), SHA1: "cccccccccccccccccccccccccccccccccccccccc"},
		})
		f := newTestB2Fs(t, fb.srv.URL, "testbucket", configmap.Simple{"hard_delete": "true"})

		obj, err := f.NewObject(ctx, "dir/target.txt")
		require.NoError(t, err)

		// Simulate concurrent deletion before Remove is invoked.
		fb.mu.Lock()
		fb.files = nil
		fb.mu.Unlock()

		err = obj.Remove(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "file_not_present")
	})

	t.Run("HardDeleteFromSubdirectoryRoot", func(t *testing.T) {
		fb := newFakeB2Server(t, seedFiles)
		f := newTestB2Fs(t, fb.srv.URL, "testbucket/dir", configmap.Simple{"hard_delete": "true"})

		obj, err := f.NewObject(ctx, "target.txt")
		require.NoError(t, err)
		require.NoError(t, obj.Remove(ctx))

		assert.Equal(t, []string{"v1", "v1-hide", "v2", "v3"}, fb.deletedIDs)
		_, err = f.NewObject(ctx, "target.txt")
		assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
	})
}
