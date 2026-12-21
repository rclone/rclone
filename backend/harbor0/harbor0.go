// Package harbor0 provides an interface to harbor0 cloud storage.
//
// harbor0 addresses files by ID, so paths are turned into folder IDs with
// rclone's directory cache. File bytes go straight to and from object storage
// through short-lived presigned URLs; the API itself only carries metadata.
//
// On an end-to-end encrypted account, names and file contents are encrypted
// here before they leave the machine (see e2ee.go), with the master key
// unwrapped from the account's passphrase or recovery key.
package harbor0

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	stdhash "hash"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/backend/harbor0/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/lib/dircache"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/rclone/rclone/lib/multipart"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/rclone/rclone/lib/readers"
	"github.com/rclone/rclone/lib/rest"
)

const (
	minSleep       = 10 * time.Millisecond
	maxSleep       = 2 * time.Second
	rateLimitSleep = 5 * time.Second // when a rate limit gives no Retry-After
	// Back to full speed after one success: a rate limit's Retry-After lasts
	// until its window ends, and the next window starts fresh.
	decayConstant   = 0
	defaultEndpoint = "https://api.harbor0.com"
	rootID          = "root"
	listChunk       = 500
	tokenPrefix     = "h0_pat_"
	// The API signs at most this many part URLs at once.
	maxSignParts = 50
	// Sent with every request: this client encrypts names and files itself, in
	// format h0e1, so an encrypted account lets its token in.
	e2eeHeader = "X-Harbor-E2EE"
	e2eeFormat = "h0e1"
)

// Register with Fs
func init() {
	fs.Register(&fs.RegInfo{
		Name:        "harbor0",
		Description: "harbor0",
		NewFs:       NewFs,
		Options: []fs.Option{{
			Name: "token",
			Help: `harbor0 API key.

Create one in the harbor0 web app under Settings → harbor0 API.
It starts with h0_pat_.`,
			Required:  true,
			Sensitive: true,
		}, {
			Name: "passphrase",
			Help: `End-to-end encryption passphrase.

Needed only if your files are end-to-end encrypted. Names and files are
then encrypted and decrypted on this computer, and the passphrase never
leaves it. This is the passphrase you set when you turned encryption on,
not your sign-in password.`,
			IsPassword: true,
		}, {
			Name: "recovery_key",
			Help: `End-to-end encryption recovery key, instead of the passphrase.

The 32-character key harbor0 showed when encryption was turned on, as in
ABCD-EFGH-... Used only when no passphrase is set.`,
			IsPassword: true,
			Advanced:   true,
		}, {
			Name:     "endpoint",
			Help:     "harbor0 API endpoint.\n\nLeave blank to use harbor0's own service.",
			Default:  "",
			Advanced: true,
		}, {
			Name:     "upload_concurrency",
			Help:     "Number of parts of one file to upload at the same time.\n\nEach part is held in memory while it uploads, and harbor0 parts are at least 64 MiB.",
			Default:  2,
			Advanced: true,
		}, {
			Name: "hard_delete",
			Help: `Delete files permanently instead of moving them to the trash.

Trashed files still count towards your storage until the trash is emptied.`,
			Default:  false,
			Advanced: true,
		}, {
			Name: "skip_junk",
			Help: `Accept but don't upload files that operating systems make as clutter.

These are macOS "._" attribute files and .DS_Store, Windows Thumbs.db and
desktop.ini, and Office "~$" lock files. Writes to them succeed without
uploading anything, and they are left out of listings. Meant for
"rclone serve" and "rclone mount", where Finder and Explorer write them;
leave it off for copy and sync so every file is transferred.`,
			Default:  false,
			Advanced: true,
		}, {
			Name:     config.ConfigEncoding,
			Help:     config.ConfigEncodingHelp,
			Advanced: true,
			// harbor0 names can't contain / \ or control characters, can't be
			// "." or "..", and can't be blank.
			Default: (encoder.Display |
				encoder.EncodeBackSlash |
				encoder.EncodeCtl |
				encoder.EncodeLeftSpace |
				encoder.EncodeRightSpace |
				encoder.EncodeInvalidUtf8),
		}},
	})
}

// Options defines the configuration for this backend
type Options struct {
	Token             string               `config:"token"`
	Passphrase        string               `config:"passphrase"`
	RecoveryKey       string               `config:"recovery_key"`
	Endpoint          string               `config:"endpoint"`
	UploadConcurrency int                  `config:"upload_concurrency"`
	HardDelete        bool                 `config:"hard_delete"`
	SkipJunk          bool                 `config:"skip_junk"`
	Enc               encoder.MultiEncoder `config:"encoding"`
}

// Fs represents a remote harbor0 drive
type Fs struct {
	name     string             // name of this remote
	root     string             // the path we are working on
	opt      Options            // parsed options
	features *fs.Features       // optional features
	srv      *rest.Client       // the API, with the token
	storage  *rest.Client       // presigned object storage URLs, without the token
	dirCache *dircache.DirCache // map of directory path to directory id
	pacer    *fs.Pacer          // pacer for API calls
	// End-to-end encryption, set from the account when the Fs is made.
	encrypted  bool         // the account uses it, so stored items may be encrypted
	sealNew    bool         // new names and files must be encrypted (false while it is being turned off)
	mixedNames bool         // a folder may hold both encrypted and plain names
	keys       *accountKeys // the unlocked keys, if encrypted
}

// Object describes a harbor0 file
type Object struct {
	fs          *Fs       // what this object is part of
	remote      string    // the remote path
	id          string    // the file's ID
	parentID    string    // ID of the folder it's in
	revision    int64     // the file's revision, for changes
	size        int64     // size of the object
	modTime     time.Time // modification time of the object
	mimeType    string    // content type
	sha256      string    // SHA-256 of the content, when known
	versionID   string    // current version
	encrypted   bool      // the current version is end-to-end encrypted; size is the plaintext's
	hasMetadata bool
	cipherMu    sync.Mutex
	cipher      *fileCipher // key of the encrypted version cipherOf, once read
	cipherOf    string
}

// ------------------------------------------------------------

// Name of the remote (as passed into NewFs)
func (f *Fs) Name() string {
	return f.name
}

// Root of the remote (as passed into NewFs)
func (f *Fs) Root() string {
	return f.root
}

// String converts this Fs to a string
func (f *Fs) String() string {
	return fmt.Sprintf("harbor0 root '%s'", f.root)
}

// Features returns the optional features of this Fs
func (f *Fs) Features() *fs.Features {
	return f.features
}

// Precision of the modification times harbor0 keeps
func (f *Fs) Precision() time.Duration {
	return time.Millisecond
}

// Hashes returns the supported hash sets.
//
// The server only knows the SHA-256 of what it stores, which for an
// encrypted account is the ciphertext, so those have none.
func (f *Fs) Hashes() hash.Set {
	if f.encrypted {
		return hash.Set(hash.None)
	}
	return hash.Set(hash.SHA256)
}

// retryErrorCodes is a slice of error codes that we will retry
var retryErrorCodes = []int{
	429, // Too Many Requests
	500, // Internal Server Error
	502, // Bad Gateway
	503, // Service Unavailable
	504, // Gateway Timeout
	509, // Bandwidth Limit Exceeded
}

// apiCode returns the harbor0 error code of err, or "".
func apiCode(err error) string {
	var apiErr *api.Error
	if errors.As(err, &apiErr) {
		return apiErr.Body.Code
	}
	return ""
}

// shouldRetry returns a boolean as to whether this resp and err
// deserve to be retried.  It returns the err as a convenience
func shouldRetry(ctx context.Context, resp *http.Response, err error) (bool, error) {
	if fserrors.ContextError(ctx, &err) {
		return false, err
	}
	switch apiCode(err) {
	case api.CodeRateLimited:
		return true, pacer.RetryAfterError(err, retryAfter(resp))
	case api.CodeConcurrent:
		// Other changes to the account kept colliding with this one; the
		// server asks for it to be sent again with the same operation ID.
		return true, err
	case api.CodeQuotaExceeded:
		return false, fserrors.FatalError(err)
	case api.CodeAuthInvalid, api.CodeDeviceRevoked, api.CodeAccountSuspended, api.CodeTokenNotAllowed:
		return false, fserrors.FatalError(err)
	case api.CodeE2EERequired, api.CodeE2EEOff, api.CodeE2EEUnsupported:
		// Encryption was turned on or off since this remote started.
		return false, fserrors.FatalError(err)
	case api.CodeTokenScope, api.CodeBackupImmutable:
		return false, fserrors.NoRetryError(fmt.Errorf("%w: %w", fs.ErrorPermissionDenied, err))
	}
	return fserrors.ShouldRetry(err) || fserrors.ShouldRetryHTTP(resp, retryErrorCodes), err
}

// retryAfter is how long a rate-limited request should wait: until the
// limit's window ends, which the API sends as Retry-After in seconds.
func retryAfter(resp *http.Response) time.Duration {
	if resp != nil {
		if value := resp.Header.Get("Retry-After"); value != "" {
			seconds, err := strconv.Atoi(value)
			if err == nil && seconds > 0 {
				return time.Duration(seconds) * time.Second
			}
			fs.Debugf(nil, "Failed to parse Retry-After: %q: %v", value, err)
		}
	}
	return rateLimitSleep
}

// errorHandler parses a non 2xx error response into an error
func errorHandler(resp *http.Response) error {
	body, err := rest.ReadBody(resp)
	if err != nil {
		body = nil
	}
	apiErr := &api.Error{StatusCode: resp.StatusCode}
	if len(body) > 0 {
		if err := json.Unmarshal(body, apiErr); err != nil || apiErr.Body.Code == "" {
			// Object storage answers in XML; keep its message.
			apiErr.Body.Message = strings.TrimSpace(string(body))
		}
	}
	return apiErr
}

// NewFs constructs an Fs from the path, container:path
func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	opt := new(Options)
	if err := configstruct.Set(m, opt); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(opt.Token, tokenPrefix) {
		return nil, errors.New("harbor0: token must be a harbor0 API key starting with " + tokenPrefix + " - create one in Settings → harbor0 API")
	}
	if opt.Endpoint == "" {
		opt.Endpoint = defaultEndpoint
	}
	if opt.UploadConcurrency < 1 {
		opt.UploadConcurrency = 1
	}
	root = strings.Trim(root, "/")
	client := fshttp.NewClient(ctx)
	f := &Fs{
		name:    name,
		root:    root,
		opt:     *opt,
		srv:     rest.NewClient(client).SetRoot(strings.TrimRight(opt.Endpoint, "/")),
		storage: rest.NewClient(client),
		pacer:   fs.NewPacer(ctx, pacer.NewDefault(pacer.MinSleep(minSleep), pacer.MaxSleep(maxSleep), pacer.DecayConstant(decayConstant))),
	}
	f.srv.SetErrorHandler(errorHandler)
	f.srv.SetHeader("Authorization", "Bearer "+opt.Token)
	f.srv.SetHeader(e2eeHeader, e2eeFormat)
	f.storage.SetErrorHandler(errorHandler)
	if err := f.unlock(ctx); err != nil {
		return nil, err
	}
	f.features = (&fs.Features{
		// Encrypted names are compared as they are, so case matters on those accounts.
		CaseInsensitive:         !f.encrypted,
		CanHaveEmptyDirectories: true,
		ReadMimeType:            true,
		// An encrypted file's type would give away what it is, so it isn't sent.
		WriteMimeType: !f.sealNew,
	}).Fill(ctx, f)

	f.dirCache = dircache.New(root, rootID, f)
	err := f.dirCache.FindRoot(ctx, false)
	if err != nil {
		// Assume it is a file
		newRoot, remote := dircache.SplitPath(root)
		tempF := *f
		tempF.dirCache = dircache.New(newRoot, rootID, &tempF)
		tempF.root = newRoot
		if err := tempF.dirCache.FindRoot(ctx, false); err != nil {
			// No root so return old f
			return f, nil
		}
		_, err := tempF.newObjectWithInfo(ctx, remote, nil)
		if err != nil {
			if err == fs.ErrorObjectNotFound {
				return f, nil
			}
			return nil, err
		}
		f.features.Fill(ctx, &tempF)
		f.dirCache = tempF.dirCache
		f.root = tempF.root
		return f, fs.ErrorIsFile
	}
	return f, nil
}

// unlocked caches master keys already unwrapped in this process, as every
// Fs for the same remote would otherwise run Argon2id again.
var (
	unlockedMu sync.Mutex
	unlocked   = map[string]*accountKeys{}
)

// unlock reads whether the account is end-to-end encrypted and, if it is,
// unwraps its master key with the configured passphrase or recovery key.
func (f *Fs) unlock(ctx context.Context) error {
	var me api.MeResponse
	if err := f.callJSON(ctx, &rest.Opts{Method: "GET", Path: "/v1/users/me"}, nil, &me); err != nil {
		return fmt.Errorf("couldn't read the account: %w", err)
	}
	if me.User.E2EE == nil {
		return nil
	}
	f.encrypted = true
	f.sealNew = me.User.E2EE.DecryptingSince == nil
	passphrase, recoveryKey := f.opt.Passphrase, f.opt.RecoveryKey
	if passphrase == "" && recoveryKey == "" {
		return errors.New("harbor0: this account's files are end-to-end encrypted - set the remote's passphrase with \"rclone config\"")
	}
	var err error
	if passphrase != "" {
		if passphrase, err = obscure.Reveal(passphrase); err != nil {
			return fmt.Errorf("harbor0: passphrase must be obscured (use \"rclone config\" or --obscure): %w", err)
		}
	} else if recoveryKey, err = obscure.Reveal(recoveryKey); err != nil {
		return fmt.Errorf("harbor0: recovery_key must be obscured (use \"rclone config\" or --obscure): %w", err)
	}
	var state api.E2EEState
	if err := f.callJSON(ctx, &rest.Opts{Method: "GET", Path: "/v1/e2ee"}, nil, &state); err != nil {
		return fmt.Errorf("couldn't read the account's encryption keys: %w", err)
	}
	e := state.E2EE
	if !e.Enabled || e.Passphrase == nil || e.Recovery == nil {
		return errors.New("harbor0: the account's encryption keys are missing")
	}
	// Until every stored file is encrypted (or, while turning off, decrypted),
	// a name may be stored either way.
	f.mixedNames = e.DecryptingSince != nil || e.Migration == nil || !e.Migration.Complete

	secret, wrapped := passphrase, e.Passphrase.Ciphertext
	if passphrase == "" {
		secret, wrapped = recoveryKey, e.Recovery.Ciphertext
	}
	sum := sha256.Sum256([]byte(f.opt.Endpoint + "\x00" + me.User.ID + "\x00" + wrapped + "\x00" + secret))
	cacheKey := hex.EncodeToString(sum[:])
	unlockedMu.Lock()
	defer unlockedMu.Unlock()
	if keys, ok := unlocked[cacheKey]; ok {
		f.keys = keys
		return nil
	}
	var master []byte
	if passphrase != "" {
		master, err = unlockWithPassphrase(e.Passphrase, passphrase)
	} else {
		master, err = unlockWithRecovery(e.Recovery, recoveryKey)
	}
	if err != nil {
		return fmt.Errorf("harbor0: couldn't unlock the account's encrypted files: %w", err)
	}
	f.keys = newAccountKeys(master)
	unlocked[cacheKey] = f.keys
	return nil
}

// toAPIName is how leaf is named on the server: encrypted when the account
// encrypts new names.
func (f *Fs) toAPIName(leaf string) (string, error) {
	name := f.opt.Enc.FromStandardName(leaf)
	if !f.sealNew {
		return name, nil
	}
	return f.keys.encryptName(name)
}

// fromAPIName turns a name from the server into a leaf. Like the apps, it
// leaves a name that doesn't decrypt as it is.
func (f *Fs) fromAPIName(name string) string {
	if f.keys != nil && isEncryptedName(name) {
		if plain, err := f.keys.decryptName(name); err == nil {
			name = plain
		} else {
			fs.Debugf(f, "Can't decrypt name %q: %v", name, err)
		}
	}
	return f.opt.Enc.ToStandardName(name)
}

// apiID turns a dircache folder ID into the API's parent ID: null for the root.
func apiID(id string) *string {
	if id == rootID {
		return nil
	}
	return &id
}

// callJSON makes an API call, retrying as needed. The operation ID, when the
// request has one, was made by the caller and stays the same across retries.
func (f *Fs) callJSON(ctx context.Context, opts *rest.Opts, request, response any) error {
	return f.pacer.Call(func() (bool, error) {
		resp, err := f.srv.CallJSON(ctx, opts, request, response)
		return shouldRetry(ctx, resp, err)
	})
}

// getItem reads an item's metadata by ID.
func (f *Fs) getItem(ctx context.Context, id string) (*api.Item, error) {
	var result api.ItemResponse
	err := f.callJSON(ctx, &rest.Opts{Method: "GET", Path: "/v1/drive/items/" + id}, nil, &result)
	if err != nil {
		return nil, err
	}
	return &result.Item, nil
}

// lookup finds the item called leaf in the folder dirID, ignoring case
// unless the name is encrypted.
func (f *Fs) lookup(ctx context.Context, dirID, leaf string) (*api.Item, error) {
	name, err := f.toAPIName(leaf)
	if err != nil {
		return nil, err
	}
	names := []string{name}
	if f.mixedNames {
		// Not yet converted: stored the other way.
		plain := f.opt.Enc.FromStandardName(leaf)
		if name == plain {
			name, err = f.keys.encryptName(plain)
			if err != nil {
				return nil, err
			}
		} else {
			name = plain
		}
		names = append(names, name)
	}
	for i, name := range names {
		var result api.ItemResponse
		opts := rest.Opts{
			Method:     "GET",
			Path:       "/v1/drive/folders/" + dirID + "/lookup",
			Parameters: url.Values{"name": {name}},
		}
		err := f.callJSON(ctx, &opts, nil, &result)
		switch code := apiCode(err); {
		case code == "":
			result.Item.Name = f.fromAPIName(result.Item.Name)
			return &result.Item, nil
		case code == api.CodeNotFound:
		case code == api.CodeParentNotFound:
			return nil, nil
		case code == api.CodeValidation && i > 0:
			// The other form isn't a valid name on the server (a plain name
			// over its length limit), so nothing can be stored that way.
		default:
			return nil, err
		}
	}
	return nil, nil
}

// readMetaDataForPath reads the metadata of the file at path
func (f *Fs) readMetaDataForPath(ctx context.Context, path string) (*api.Item, error) {
	leaf, directoryID, err := f.dirCache.FindPath(ctx, path, false)
	if err != nil {
		if err == fs.ErrorDirNotFound {
			return nil, fs.ErrorObjectNotFound
		}
		return nil, err
	}
	item, err := f.lookup(ctx, directoryID, leaf)
	if err != nil {
		return nil, err
	}
	if item == nil || item.Type != api.TypeFile {
		return nil, fs.ErrorObjectNotFound
	}
	return item, nil
}

// FindLeaf finds a directory of name leaf in the folder with ID pathID
func (f *Fs) FindLeaf(ctx context.Context, pathID, leaf string) (pathIDOut string, found bool, err error) {
	item, err := f.lookup(ctx, pathID, leaf)
	if err != nil || item == nil || item.Type != api.TypeFolder {
		return "", false, err
	}
	return item.ID, true, nil
}

// CreateDir makes a directory with pathID as parent and name leaf
func (f *Fs) CreateDir(ctx context.Context, pathID, leaf string) (newID string, err error) {
	name, err := f.toAPIName(leaf)
	if err != nil {
		return "", err
	}
	var result api.ItemResponse
	request := api.CreateFolder{
		OperationID: uuid.NewString(),
		ParentID:    apiID(pathID),
		Name:        name,
	}
	err = f.callJSON(ctx, &rest.Opts{Method: "POST", Path: "/v1/drive/folders"}, &request, &result)
	if err != nil {
		return "", fmt.Errorf("failed to create folder %q: %w", leaf, err)
	}
	return result.Item.ID, nil
}

// listAll calls fn on every item in the folder dirID until fn returns true.
func (f *Fs) listAll(ctx context.Context, dirID string, fn func(*api.Item) bool) (found bool, err error) {
	opts := rest.Opts{
		Method:     "GET",
		Path:       "/v1/drive/folders/" + dirID + "/children",
		Parameters: url.Values{"limit": {fmt.Sprint(listChunk)}},
	}
	for {
		var result api.ListResponse
		err = f.callJSON(ctx, &opts, nil, &result)
		if err != nil {
			if code := apiCode(err); code == api.CodeNotFound || code == api.CodeParentNotFound {
				return false, fs.ErrorDirNotFound
			}
			return false, fmt.Errorf("couldn't list files: %w", err)
		}
		for i := range result.Items {
			item := &result.Items[i]
			if item.DeletedAt != nil {
				continue
			}
			item.Name = f.fromAPIName(item.Name)
			if fn(item) {
				return true, nil
			}
		}
		if result.NextCursor == nil || *result.NextCursor == "" {
			return false, nil
		}
		opts.Parameters.Set("cursor", *result.NextCursor)
	}
}

// List the objects and directories in dir into entries.
func (f *Fs) List(ctx context.Context, dir string) (entries fs.DirEntries, err error) {
	directoryID, err := f.dirCache.FindDir(ctx, dir, false)
	if err != nil {
		return nil, err
	}
	var iErr error
	_, err = f.listAll(ctx, directoryID, func(item *api.Item) bool {
		remote := path.Join(dir, item.Name)
		switch item.Type {
		case api.TypeFolder:
			f.dirCache.Put(remote, item.ID)
			d := fs.NewDir(remote, item.ModTime()).SetID(item.ID).SetParentID(directoryID)
			entries = append(entries, d)
		case api.TypeFile:
			if f.skipped(remote) {
				return false
			}
			o, err := f.newObjectWithInfo(ctx, remote, item)
			if err != nil {
				iErr = err
				return true
			}
			entries = append(entries, o)
		}
		return false
	})
	if err != nil {
		return nil, err
	}
	return entries, iErr
}

// newObjectWithInfo makes an Object from info, or reads it if info is nil.
func (f *Fs) newObjectWithInfo(ctx context.Context, remote string, info *api.Item) (fs.Object, error) {
	o := &Object{fs: f, remote: remote}
	var err error
	if info != nil {
		o.setMetaData(info)
	} else {
		err = o.readMetaData(ctx)
	}
	if err != nil {
		return nil, err
	}
	return o, nil
}

// NewObject finds the Object at remote.  If it can't be found
// it returns the error fs.ErrorObjectNotFound.
func (f *Fs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	if f.skipped(remote) {
		return nil, fs.ErrorObjectNotFound
	}
	return f.newObjectWithInfo(ctx, remote, nil)
}

// isJunk reports whether a file name is clutter an operating system writes
// beside real files: macOS attribute files and folder settings, Windows
// thumbnails and folder settings, and Office lock files.
func isJunk(leaf string) bool {
	switch strings.ToLower(leaf) {
	case ".ds_store", "thumbs.db", "desktop.ini":
		return true
	}
	return strings.HasPrefix(leaf, "._") || strings.HasPrefix(leaf, "~$")
}

// skipped reports whether skip_junk hides and drops the file at remote.
func (f *Fs) skipped(remote string) bool {
	return f.opt.SkipJunk && isJunk(path.Base(remote))
}

// Put the object
//
// The object doesn't exist yet: Update is used for existing objects.
func (f *Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	existing, err := f.NewObject(ctx, src.Remote())
	switch err {
	case nil:
		return existing, existing.Update(ctx, in, src, options...)
	case fs.ErrorObjectNotFound:
		o := &Object{fs: f, remote: src.Remote()}
		return o, o.Update(ctx, in, src, options...)
	default:
		return nil, err
	}
}

// Mkdir creates the container if it doesn't exist
func (f *Fs) Mkdir(ctx context.Context, dir string) error {
	_, err := f.dirCache.FindDir(ctx, dir, true)
	return err
}

// mutate changes the item id at revision. For trash and permanent delete the
// request is a DELETE, and the item's new state is not returned.
func (f *Fs) mutate(ctx context.Context, method, apiPath string, request any) (*api.Item, error) {
	var result api.ItemResponse
	err := f.callJSON(ctx, &rest.Opts{Method: method, Path: apiPath}, request, &result)
	if err != nil {
		return nil, err
	}
	return &result.Item, nil
}

// remove trashes the item, then deletes it for good if hard_delete is set.
func (f *Fs) remove(ctx context.Context, id string, revision int64) error {
	item, err := f.mutate(ctx, "DELETE", "/v1/drive/items/"+id, &api.Mutation{
		OperationID:  uuid.NewString(),
		BaseRevision: revision,
	})
	if err != nil {
		return err
	}
	if !f.opt.HardDelete {
		return nil
	}
	_, err = f.mutate(ctx, "DELETE", "/v1/drive/items/"+id+"/permanent", &api.Mutation{
		OperationID:  uuid.NewString(),
		BaseRevision: item.Revision,
	})
	return err
}

// purgeCheck removes the directory dir; if check is set it must be empty.
func (f *Fs) purgeCheck(ctx context.Context, dir string, check bool) error {
	root := path.Join(f.root, dir)
	if root == "" {
		return errors.New("can't purge the root of My Drive")
	}
	dirID, err := f.dirCache.FindDir(ctx, dir, false)
	if err != nil {
		return err
	}
	if check {
		found, err := f.listAll(ctx, dirID, func(*api.Item) bool { return true })
		if err != nil {
			return err
		}
		if found {
			return fs.ErrorDirectoryNotEmpty
		}
	}
	item, err := f.getItem(ctx, dirID)
	if err != nil {
		return err
	}
	if err := f.remove(ctx, dirID, item.Revision); err != nil {
		return err
	}
	f.dirCache.FlushDir(dir)
	return nil
}

// Rmdir deletes the directory dir, which must be empty.
func (f *Fs) Rmdir(ctx context.Context, dir string) error {
	return f.purgeCheck(ctx, dir, true)
}

// Purge deletes the directory dir and everything in it.
func (f *Fs) Purge(ctx context.Context, dir string) error {
	return f.purgeCheck(ctx, dir, false)
}

// CleanUp empties the trash.
func (f *Fs) CleanUp(ctx context.Context) error {
	return f.callJSON(ctx, &rest.Opts{Method: "POST", Path: "/v1/drive/trash/empty"}, &api.EmptyTrash{OperationID: uuid.NewString()}, nil)
}

// About gets quota information
func (f *Fs) About(ctx context.Context) (*fs.Usage, error) {
	var me api.MeResponse
	if err := f.callJSON(ctx, &rest.Opts{Method: "GET", Path: "/v1/users/me"}, nil, &me); err != nil {
		return nil, err
	}
	used := me.Storage.UsedBytes + me.Storage.ReservedBytes
	return &fs.Usage{
		Total: fs.NewUsageValue(me.Storage.QuotaBytes),
		Used:  fs.NewUsageValue(used),
		Free:  fs.NewUsageValue(me.Storage.AvailableBytes),
	}, nil
}

// move moves and/or renames the item id in one atomic request.
func (f *Fs) move(ctx context.Context, id string, revision int64, dstDirID, dstLeaf string) (*api.Item, error) {
	name, err := f.toAPIName(dstLeaf)
	if err != nil {
		return nil, err
	}
	request := api.MoveRequest{
		OperationID:  uuid.NewString(),
		BaseRevision: revision,
		ParentID:     apiID(dstDirID),
		Name:         name,
	}
	item, err := f.mutate(ctx, "POST", "/v1/drive/items/"+id+"/move", &request)
	if err != nil {
		return nil, err
	}
	item.Name = f.fromAPIName(item.Name)
	return item, nil
}

// Move src to this remote using server-side move operations.
func (f *Fs) Move(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	srcObj, ok := src.(*Object)
	if !ok {
		fs.Debugf(src, "Can't move - not same remote type")
		return nil, fs.ErrorCantMove
	}
	if srcObj.dropped() {
		// Nothing was uploaded, so there is nothing to move on the server.
		if !f.skipped(remote) {
			return nil, fs.ErrorCantMove
		}
		return &Object{fs: f, remote: remote, size: srcObj.size, modTime: srcObj.modTime, mimeType: srcObj.mimeType, hasMetadata: true}, nil
	}
	if err := srcObj.readMetaData(ctx); err != nil {
		return nil, err
	}
	dstLeaf, dstDirID, err := f.dirCache.FindPath(ctx, remote, true)
	if err != nil {
		return nil, err
	}
	item, err := f.move(ctx, srcObj.id, srcObj.revision, dstDirID, dstLeaf)
	if err != nil {
		return nil, err
	}
	return f.newObjectWithInfo(ctx, remote, item)
}

// DirMove moves src, srcRemote to this remote at dstRemote using server-side
// move operations.
func (f *Fs) DirMove(ctx context.Context, src fs.Fs, srcRemote, dstRemote string) error {
	srcFs, ok := src.(*Fs)
	if !ok {
		fs.Debugf(srcFs, "Can't move directory - not same remote type")
		return fs.ErrorCantDirMove
	}
	srcID, _, _, dstDirID, dstLeaf, err := f.dirCache.DirMove(ctx, srcFs.dirCache, srcFs.root, srcRemote, f.root, dstRemote)
	if err != nil {
		return err
	}
	item, err := f.getItem(ctx, srcID)
	if err != nil {
		return err
	}
	if _, err := f.move(ctx, srcID, item.Revision, dstDirID, dstLeaf); err != nil {
		return err
	}
	srcFs.dirCache.FlushDir(srcRemote)
	return nil
}

// DirCacheFlush resets the directory cache - used in testing as an
// optional interface
func (f *Fs) DirCacheFlush() {
	f.dirCache.ResetRoot()
}

// ------------------------------------------------------------

// Fs returns the parent Fs
func (o *Object) Fs() fs.Info {
	return o.fs
}

// Return a string version
func (o *Object) String() string {
	if o == nil {
		return "<nil>"
	}
	return o.remote
}

// Remote returns the remote path
func (o *Object) Remote() string {
	return o.remote
}

// Hash returns the SHA-256 of the object.
func (o *Object) Hash(ctx context.Context, t hash.Type) (string, error) {
	if t != hash.SHA256 || o.fs.encrypted {
		return "", hash.ErrUnsupported
	}
	if o.sha256 == "" && o.id != "" && o.versionID != "" {
		// Listings of some older files carry no hash, so read it from the version.
		var result api.VersionsResponse
		if err := o.fs.callJSON(ctx, &rest.Opts{Method: "GET", Path: "/v1/drive/items/" + o.id + "/versions"}, nil, &result); err != nil {
			return "", err
		}
		for _, v := range result.Items {
			if v.ID == o.versionID {
				o.sha256 = v.ContentHash
			}
		}
	}
	return o.sha256, nil
}

// Size returns the size of an object in bytes
func (o *Object) Size() int64 {
	return o.size
}

// setMetaData sets the metadata from info
func (o *Object) setMetaData(info *api.Item) {
	o.hasMetadata = true
	o.id = info.ID
	o.parentID = rootID
	if info.ParentID != nil {
		o.parentID = *info.ParentID
	}
	o.revision = info.Revision
	o.size = info.SizeBytes
	o.modTime = info.ModTime()
	o.mimeType = ""
	if info.MimeType != nil {
		o.mimeType = *info.MimeType
	}
	o.sha256 = ""
	if info.ContentHash != nil {
		o.sha256 = *info.ContentHash
	}
	o.encrypted = info.Encrypted
	if o.encrypted {
		// The server has the ciphertext's size and hash, and no type.
		o.size = plainSize(info.SizeBytes)
		o.sha256 = ""
		o.mimeType = fs.MimeTypeFromName(o.remote)
	}
	o.versionID = ""
	if info.CurrentVersionID != nil {
		o.versionID = *info.CurrentVersionID
	}
}

// readMetaData gets the metadata if it hasn't already been fetched
func (o *Object) readMetaData(ctx context.Context) error {
	if o.hasMetadata {
		return nil
	}
	info, err := o.fs.readMetaDataForPath(ctx, o.remote)
	if err != nil {
		return err
	}
	o.setMetaData(info)
	return nil
}

// ModTime returns the modification time of the object
func (o *Object) ModTime(ctx context.Context) time.Time {
	if err := o.readMetaData(ctx); err != nil {
		fs.Logf(o, "Failed to read metadata: %v", err)
		return time.Now()
	}
	return o.modTime
}

// SetModTime sets the modification time of the object
func (o *Object) SetModTime(ctx context.Context, modTime time.Time) error {
	if o.dropped() {
		o.modTime = modTime
		return nil
	}
	if err := o.readMetaData(ctx); err != nil {
		return err
	}
	request := api.SetModified{BaseRevision: o.revision, ModifiedAt: formatTime(modTime)}
	item, err := o.fs.mutate(ctx, "PATCH", "/v1/drive/items/"+o.id+"/modified", &request)
	if err != nil {
		return err
	}
	o.setMetaData(item)
	return nil
}

// Storable returns a boolean showing whether this object storable
func (o *Object) Storable() bool {
	return true
}

// Open an object for read
func (o *Object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	if o.dropped() {
		return nil, fs.ErrorObjectNotFound
	}
	if err := o.readMetaData(ctx); err != nil {
		return nil, err
	}
	var download api.DownloadResponse
	err := o.fs.callJSON(ctx, &rest.Opts{Method: "POST", Path: "/v1/downloads"}, &api.DownloadRequest{DriveItemID: o.id}, &download)
	if err != nil {
		return nil, err
	}
	if o.encrypted {
		return o.openEncrypted(ctx, download.DownloadURL, options)
	}
	fs.FixRangeOption(options, o.size)
	return o.fs.fetch(ctx, download.DownloadURL, options)
}

// fetch reads a presigned download URL.
func (f *Fs) fetch(ctx context.Context, downloadURL string, options []fs.OpenOption) (io.ReadCloser, error) {
	var resp *http.Response
	opts := rest.Opts{Method: "GET", RootURL: downloadURL, Options: options}
	err := f.pacer.Call(func() (bool, error) {
		var err error
		resp, err = f.storage.Call(ctx, &opts)
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// openEncrypted reads and decrypts the chunks of an encrypted file that hold
// the range options ask for.
func (o *Object) openEncrypted(ctx context.Context, downloadURL string, options []fs.OpenOption) (io.ReadCloser, error) {
	if o.fs.keys == nil {
		return nil, errors.New("harbor0: file is end-to-end encrypted - set the remote's passphrase")
	}
	var offset, limit int64 = 0, -1
	for _, option := range options {
		switch x := option.(type) {
		case *fs.SeekOption:
			offset = x.Offset
		case *fs.RangeOption:
			offset, limit = x.Decode(o.size)
		default:
			if option.Mandatory() {
				fs.Logf(o, "Unsupported mandatory option: %v", option)
			}
		}
	}
	if limit < 0 || offset+limit > o.size {
		limit = o.size - offset
	}
	if limit <= 0 {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	start, end := storedRange(o.size, offset, limit)
	o.cipherMu.Lock()
	c := o.cipher
	if o.cipherOf != o.versionID {
		c = nil
	}
	o.cipherMu.Unlock()
	from := start
	if c == nil && start == headerSize {
		// Read the header with the first chunk.
		from = 0
	}
	in, err := o.fs.fetch(ctx, downloadURL, []fs.OpenOption{&fs.RangeOption{Start: from, End: end - 1}})
	if err != nil {
		return nil, err
	}
	if c == nil {
		header := make([]byte, headerSize)
		if from == 0 {
			_, err = io.ReadFull(in, header)
		} else {
			var head io.ReadCloser
			head, err = o.fs.fetch(ctx, downloadURL, []fs.OpenOption{&fs.RangeOption{Start: 0, End: headerSize - 1}})
			if err == nil {
				_, err = io.ReadFull(head, header)
				_ = head.Close()
			}
		}
		if err == nil {
			c, err = o.fs.keys.openFileCipher(header)
		}
		if err != nil {
			_ = in.Close()
			return nil, fmt.Errorf("couldn't read the encrypted file's header: %w", err)
		}
		o.cipherMu.Lock()
		o.cipher, o.cipherOf = c, o.versionID
		o.cipherMu.Unlock()
	}
	return c.decrypt(in, o.size, offset, limit), nil
}

// dropped reports whether the object is junk that skip_junk accepted without
// uploading, so it exists only in this process.
func (o *Object) dropped() bool {
	return o.id == "" && o.hasMetadata
}

// Update the object with the contents of the io.Reader, modTime and size
func (o *Object) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	if o.id == "" && o.fs.skipped(o.remote) {
		// Read the contents so the client sees a normal write, then forget them.
		n, err := io.Copy(io.Discard, in)
		if err != nil {
			return err
		}
		o.hasMetadata = true
		o.size = n
		o.modTime = src.ModTime(ctx)
		o.mimeType = fs.MimeType(ctx, src)
		fs.Debugf(o, "Skipped junk file (skip_junk)")
		return nil
	}
	size := src.Size()
	if size < 0 {
		return errors.New("harbor0 needs to know a file's size before uploading it")
	}
	leaf, dirID, err := o.fs.dirCache.FindPath(ctx, o.remote, true)
	if err != nil {
		return err
	}
	name, err := o.fs.toAPIName(leaf)
	if err != nil {
		return err
	}
	request := api.CreateUpload{
		OperationID: uuid.NewString(),
		ParentID:    apiID(dirID),
		Name:        name,
		SizeBytes:   size,
		MimeType:    fs.MimeType(ctx, src),
		ModifiedAt:  formatTime(src.ModTime(ctx)),
	}
	declared, _ := src.Hash(ctx, hash.SHA256)
	plain := sha256.New()
	body := io.TeeReader(in, plain)
	stored := plain
	var c *fileCipher
	if o.fs.sealNew {
		if c, err = o.fs.keys.newFileCipher(); err != nil {
			return err
		}
		stored = sha256.New()
		body = io.TeeReader(c.encrypt(body, size), stored)
		// The server learns only the encrypted size, and checks the
		// ciphertext's hash when the upload completes.
		request.SizeBytes = encryptedSize(size)
		request.MimeType = "application/octet-stream"
		request.Encrypted = true
	} else {
		request.ContentHash = declared
	}
	if o.id != "" {
		request.DriveItemID = o.id
		request.BaseRevision = o.revision
		request.ParentID = apiID(o.parentID)
	}
	var created api.UploadResponse
	err = o.fs.callJSON(ctx, &rest.Opts{Method: "POST", Path: "/v1/uploads"}, &request, &created)
	if err != nil {
		return fmt.Errorf("failed to start upload: %w", err)
	}
	w := &chunkWriter{
		f:      o.fs,
		upload: created.Upload,
		count:  int(max(1, (request.SizeBytes+created.Upload.PartSizeBytes-1)/created.Upload.PartSizeBytes)),
		stored: stored,
		signed: map[int]api.SignedPart{},
		check: func() error {
			if sum := hex.EncodeToString(plain.Sum(nil)); declared != "" && declared != sum {
				return fmt.Errorf("source changed while uploading: SHA-256 %s, expected %s", sum, declared)
			}
			return nil
		},
	}
	_, err = multipart.UploadMultipart(ctx, storedInfo{src, request.SizeBytes}, body, multipart.UploadMultipartOptions{
		Open:        preparedUpload{w},
		OpenOptions: options,
	})
	if err != nil {
		return err
	}
	o.setMetaData(w.item)
	if c != nil {
		o.cipherMu.Lock()
		o.cipher, o.cipherOf = c, o.versionID
		o.cipherMu.Unlock()
	}
	return nil
}

// storedInfo is src with the size of its bytes as stored.
type storedInfo struct {
	fs.ObjectInfo
	size int64
}

// Size returns the stored size.
func (s storedInfo) Size() int64 {
	return s.size
}

// preparedUpload hands lib/multipart an upload that already exists.
//
// The Fs itself doesn't offer OpenChunkWriter: the server checks the SHA-256
// of the whole stored file, which can only be worked out reading it in order,
// so chunks written out of order by multi-thread copies can't be completed.
type preparedUpload struct {
	w *chunkWriter
}

// OpenChunkWriter returns the upload's chunk writer, with the part size the
// server chose.
func (p preparedUpload) OpenChunkWriter(ctx context.Context, remote string, src fs.ObjectInfo, options ...fs.OpenOption) (fs.ChunkWriterInfo, fs.ChunkWriter, error) {
	return fs.ChunkWriterInfo{
		ChunkSize:   p.w.upload.PartSizeBytes,
		Concurrency: p.w.f.opt.UploadConcurrency,
	}, p.w, nil
}

// chunkWriter uploads the parts of one upload to object storage.
type chunkWriter struct {
	f      *Fs
	upload api.Upload
	count  int          // parts the server expects
	stored stdhash.Hash // SHA-256 of the stored bytes, fed as lib/multipart reads them in order
	check  func() error // called before completing
	mu     sync.Mutex   // protects signed and parts
	signed map[int]api.SignedPart
	parts  []api.CompletedPart
	item   *api.Item // the file, once completed
}

// sign returns a fresh URL for part n, signing a batch of the parts after it too.
func (w *chunkWriter) sign(ctx context.Context, n int) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if part, ok := w.signed[n]; ok {
		delete(w.signed, n)
		if t, err := time.Parse(time.RFC3339Nano, part.ExpiresAt); err == nil && time.Until(t) > time.Minute {
			return part.UploadURL, nil
		}
	}
	numbers := []int{}
	for i := n; i <= w.count && len(numbers) < min(maxSignParts, w.f.opt.UploadConcurrency*2); i++ {
		numbers = append(numbers, i)
	}
	var result api.SignPartsResponse
	err := w.f.callJSON(ctx, &rest.Opts{Method: "POST", Path: "/v1/uploads/" + w.upload.ID + "/parts"}, &api.SignParts{PartNumbers: numbers}, &result)
	if err != nil {
		return "", err
	}
	for _, part := range result.Parts {
		w.signed[part.PartNumber] = part
	}
	part, ok := w.signed[n]
	if !ok {
		return "", fmt.Errorf("server didn't sign part %d", n)
	}
	delete(w.signed, n)
	return part.UploadURL, nil
}

// WriteChunk uploads chunk number chunkNumber (from 0) as part chunkNumber+1,
// signing a new URL on each attempt.
func (w *chunkWriter) WriteChunk(ctx context.Context, chunkNumber int, reader io.ReadSeeker) (int64, error) {
	n := chunkNumber + 1
	if n > w.count {
		return 0, fmt.Errorf("source is longer than the %d parts the upload has", w.count)
	}
	length, err := reader.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, err
	}
	var etag string
	err = w.f.pacer.Call(func() (bool, error) {
		uploadURL, err := w.sign(ctx, n)
		if err != nil {
			return false, err
		}
		if _, err := reader.Seek(0, io.SeekStart); err != nil {
			return false, err
		}
		opts := rest.Opts{
			Method:        "PUT",
			RootURL:       uploadURL,
			Body:          readers.NoCloser(reader),
			ContentLength: &length,
			NoResponse:    true,
		}
		resp, err := w.f.storage.Call(ctx, &opts)
		if err == nil {
			etag = resp.Header.Get("ETag")
			if etag == "" {
				return false, errors.New("object storage returned no ETag")
			}
		}
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		return 0, fmt.Errorf("failed to upload part %d: %w", n, err)
	}
	w.mu.Lock()
	w.parts = append(w.parts, api.CompletedPart{PartNumber: n, ETag: etag})
	w.mu.Unlock()
	return length, nil
}

// Close completes the upload, once every part is stored.
func (w *chunkWriter) Close(ctx context.Context) error {
	if err := w.check(); err != nil {
		return err
	}
	sort.Slice(w.parts, func(i, j int) bool { return w.parts[i].PartNumber < w.parts[j].PartNumber })
	var result api.ItemResponse
	request := api.CompleteUpload{Parts: w.parts, ContentHash: hex.EncodeToString(w.stored.Sum(nil))}
	err := w.f.callJSON(ctx, &rest.Opts{Method: "POST", Path: "/v1/uploads/" + w.upload.ID + "/complete"}, &request, &result)
	if err != nil {
		return fmt.Errorf("failed to complete upload: %w", err)
	}
	result.Item.Name = w.f.fromAPIName(result.Item.Name)
	w.item = &result.Item
	return nil
}

// Abort cancels the upload, releasing the storage it reserved.
func (w *chunkWriter) Abort(ctx context.Context) error {
	return w.f.callJSON(context.WithoutCancel(ctx), &rest.Opts{Method: "DELETE", Path: "/v1/uploads/" + w.upload.ID, NoResponse: true}, nil, nil)
}

// Remove an object
func (o *Object) Remove(ctx context.Context) error {
	if o.dropped() {
		return nil
	}
	if err := o.readMetaData(ctx); err != nil {
		return err
	}
	return o.fs.remove(ctx, o.id, o.revision)
}

// ID returns the ID of the Object if known, or "" if not
func (o *Object) ID() string {
	return o.id
}

// ParentID returns the ID of the Object parent if known, or "" if not
func (o *Object) ParentID() string {
	return o.parentID
}

// MimeType of an Object if known, "" otherwise
func (o *Object) MimeType(ctx context.Context) string {
	return o.mimeType
}

// formatTime formats t the way the API expects: UTC with milliseconds.
func formatTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// Check the interfaces are satisfied
var (
	_ fs.Fs              = (*Fs)(nil)
	_ fs.Purger          = (*Fs)(nil)
	_ fs.CleanUpper      = (*Fs)(nil)
	_ fs.Abouter         = (*Fs)(nil)
	_ fs.Mover           = (*Fs)(nil)
	_ fs.DirMover        = (*Fs)(nil)
	_ fs.DirCacheFlusher = (*Fs)(nil)
	_ fs.Object          = (*Object)(nil)
	_ fs.IDer            = (*Object)(nil)
	_ fs.ParentIDer      = (*Object)(nil)
	_ fs.MimeTyper       = (*Object)(nil)
	_ fs.OpenChunkWriter = preparedUpload{}
	_ fs.ChunkWriter     = (*chunkWriter)(nil)
)
