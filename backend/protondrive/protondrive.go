//go:build (linux && (386 || amd64 || arm || arm64 || loong64 || ppc64le || riscv64 || s390x)) || (windows && (386 || amd64 || arm64)) || (darwin && (amd64 || arm64)) || (freebsd && (386 || amd64 || arm || arm64)) || ((netbsd || openbsd) && amd64)

// Package protondrive implements the Proton Drive backend
package protondrive

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-semver/semver"
	"github.com/pquerna/otp/totp"
	"github.com/rclone/rclone/backend/protondrive/sdk"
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
	"github.com/rclone/rclone/lib/readers"
)

const (
	clientUIDKey           = "client_uid"
	clientAccessTokenKey   = "client_access_token"
	clientRefreshTokenKey  = "client_refresh_token"
	clientSaltedKeyPassKey = "client_salted_key_pass"
)

var (
	errCanNotPurgeRootDirectory    = errors.New("can't purge root directory")
	protonDriveInvalidVersionChars = regexp.MustCompile(`[^0-9A-Za-z.+-]+`)

	// These are replaced in tests
	newTransport = func(ctx context.Context) http.RoundTripper { return fshttp.NewTransport(ctx) }
	maxTimer     time.Duration
)

// Register with Fs
func init() {
	fs.Register(&fs.RegInfo{
		Name:        "protondrive",
		Description: "Proton Drive",
		NewFs:       NewFs,
		Options: []fs.Option{{
			Name: "username",
			Help: `The username of your proton account

This is a third-party application not officially supported by Proton.`,
			Required: true,
		}, {
			Name:       "password",
			Help:       "The password of your proton account.",
			Required:   true,
			IsPassword: true,
		}, {
			Name: "mailbox_password",
			Help: `The mailbox password of your two-password proton account.

For more information regarding the mailbox password, please check the 
following official knowledge base article: 
https://proton.me/support/the-difference-between-the-mailbox-password-and-login-password
`,
			IsPassword: true,
			Advanced:   true,
		}, {
			Name: "2fa",
			Help: `The 2FA code

The value can also be provided with --protondrive-2fa=000000

The 2FA code of your proton drive account if the account is set up with 
two-factor authentication`,
			Required:  false,
			Sensitive: true,
		}, {
			Name: "otp_secret_key",
			Help: `The OTP secret key

The value can also be provided with --protondrive-otp-secret-key=ABCDEFGHIJKLMNOPQRSTUVWXYZ234567

The OTP secret key of your proton drive account if the account is set up with 
two-factor authentication`,
			Required:   false,
			Sensitive:  true,
			IsPassword: true,
		}, {
			Name:      clientUIDKey,
			Help:      "Client uid key (internal use only)",
			Required:  false,
			Advanced:  true,
			Sensitive: true,
			Hide:      fs.OptionHideBoth,
			Written:   true,
		}, {
			Name:      clientAccessTokenKey,
			Help:      "Client access token key (internal use only)",
			Required:  false,
			Advanced:  true,
			Sensitive: true,
			Hide:      fs.OptionHideBoth,
			Written:   true,
		}, {
			Name:      clientRefreshTokenKey,
			Help:      "Client refresh token key (internal use only)",
			Required:  false,
			Advanced:  true,
			Sensitive: true,
			Hide:      fs.OptionHideBoth,
			Written:   true,
		}, {
			Name:      clientSaltedKeyPassKey,
			Help:      "Client salted key pass key (internal use only)",
			Required:  false,
			Advanced:  true,
			Sensitive: true,
			Hide:      fs.OptionHideBoth,
			Written:   true,
		}, {
			Name:     config.ConfigEncoding,
			Help:     config.ConfigEncodingHelp,
			Advanced: true,
			Default: (encoder.Base |
				encoder.EncodeInvalidUtf8 |
				encoder.EncodeLeftSpace |
				encoder.EncodeRightSpace),
		}, {
			Name: "original_file_size",
			Help: `Return the file size before encryption
			
The size of the encrypted file will be different from (bigger than) the 
original file size. Unless there is a reason to return the file size 
after encryption is performed, otherwise, set this option to true, as 
features like Open() which will need to be supplied with original content 
size, will fail to operate properly`,
			Advanced: true,
			Default:  true,
		}, {
			Name: "app_version",
			Help: `The app version string 

			The app version string identifies the client that is currently performing
			the API request. Third-party Proton Drive integrations should use the form
			external-drive-<project>@<version>. If this option is left empty, rclone
			derives a compliant value from its own version. This value is sent with
			every API request; the option itself is optional.`,
			Advanced: true,
		}, {
			Name: "replace_existing_draft",
			Help: `Create a new revision when filename conflict is detected

When a file upload is cancelled or failed before completion, a draft will be 
created and the subsequent upload of the same file to the same location will be 
reported as a conflict.

The value can also be set by --protondrive-replace-existing-draft=true

If the option is set to true, the draft will be replaced and then the upload 
operation will restart. If there are other clients also uploading at the same 
file location at the same time, the behavior is currently unknown. Need to set 
to true for integration tests.
If the option is set to false, an error "a draft exist - usually this means a 
file is being uploaded at another client, or, there was a failed upload attempt" 
will be returned, and no upload will happen.`,
			Advanced: true,
			Default:  false,
		}, {
			Name: "enable_caching",
			Help: `Cache the metadata of files and folders to reduce API calls

Files made or deleted by other clients are visible immediately, but it
can take about 30 seconds until other changes made by them are. If that
is a problem disable this, which makes rclone slower.`,
			Advanced: true,
			Default:  true,
		}},
	})
}

// Options defines the configuration for this backend
type Options struct {
	Username        string `config:"username"`
	Password        string `config:"password"`
	MailboxPassword string `config:"mailbox_password"`
	TwoFA           string `config:"2fa"`
	OtpSecretKey    string `config:"otp_secret_key"`

	// advanced
	Enc                  encoder.MultiEncoder `config:"encoding"`
	ReportOriginalSize   bool                 `config:"original_file_size"`
	AppVersion           string               `config:"app_version"`
	EnableCaching        bool                 `config:"enable_caching"`
	ReplaceExistingDraft bool                 `config:"replace_existing_draft"`
}

// Fs represents a remote proton drive
type Fs struct {
	name         string             // name of this remote
	root         string             // the path we are working on
	opt          Options            // parsed config options
	features     *fs.Features       // optional features
	dirCache     *dircache.DirCache // map of encoded directory path to UID
	drive        *sdk.Client        // the connection, shared by the Fs with the same key
	key          string             // identifies the connection
	shutdownOnce sync.Once
}

// Object describes an object
type Object struct {
	fs     *Fs       // what this object is part of
	remote string    // the remote path (relative to the fs.root)
	node   *sdk.Node // the file, which must not be changed
}

//------------------------------------------------------------------------------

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
	return fmt.Sprintf("proton drive root '%s'", f.root)
}

// Features returns the optional features of this Fs
func (f *Fs) Features() *fs.Features {
	return f.features
}

// sanitizePath converts a path to the encoded form used by dirCache
func (f *Fs) sanitizePath(_path string) string {
	_path = path.Clean(_path)
	if _path == "." || _path == "/" {
		return ""
	}

	return f.opt.Enc.FromStandardPath(_path)
}

// join returns the remote of the node name in dir
func (f *Fs) join(dir, name string) string {
	return path.Join(dir, f.opt.Enc.ToStandardName(name))
}

func getCredentials(m configmap.Mapper) (creds sdk.Credentials) {
	creds.UID, _ = m.Get(clientUIDKey)
	creds.AccessToken, _ = m.Get(clientAccessTokenKey)
	creds.RefreshToken, _ = m.Get(clientRefreshTokenKey)
	creds.SaltedKeyPass, _ = m.Get(clientSaltedKeyPassKey)
	return creds
}

func setCredentials(m configmap.Mapper, creds sdk.Credentials) {
	m.Set(clientUIDKey, creds.UID)
	m.Set(clientAccessTokenKey, creds.AccessToken)
	m.Set(clientRefreshTokenKey, creds.RefreshToken)
	m.Set(clientSaltedKeyPassKey, creds.SaltedKeyPass)
}

func protonDriveAppVersionFromRcloneVersion(version string) string {
	const fallback = "external-drive-rclone@1.0.0-stable"

	version = strings.TrimSpace(strings.TrimPrefix(version, "v"))
	version = protonDriveInvalidVersionChars.ReplaceAllString(version, "-")
	if version == "" {
		return fallback
	}

	parsedVersion, err := semver.NewVersion(version)
	if err != nil {
		return fallback
	}

	appVersion := fmt.Sprintf(
		"external-drive-rclone@%d.%d.%d",
		parsedVersion.Major,
		parsedVersion.Minor,
		parsedVersion.Patch,
	)

	metadataParts := protonDriveMetadataParts(parsedVersion.Metadata)
	preRelease := strings.ToLower(string(parsedVersion.PreRelease))

	switch {
	case preRelease == "":
		return protonDriveJoinAppVersion(appVersion, "-stable", metadataParts)
	case preRelease == "dev":
		return protonDriveJoinAppVersion(appVersion, "-dev", metadataParts)
	case preRelease == "beta" || strings.HasPrefix(preRelease, "beta."):
		betaSuffix, betaMetadataParts := protonDriveBetaSuffixAndMetadata(preRelease)
		return protonDriveJoinAppVersion(appVersion, betaSuffix, append(betaMetadataParts, metadataParts...))
	default:
		return fallback
	}
}

func protonDriveMetadataParts(metadata string) []string {
	if metadata == "" {
		return nil
	}

	parts := strings.Split(metadata, ".")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func protonDriveBetaSuffixAndMetadata(preRelease string) (suffix string, metadata []string) {
	suffix = "-beta"
	remainder := strings.TrimPrefix(strings.TrimPrefix(preRelease, "beta"), ".")
	if remainder == "" {
		return suffix, nil
	}

	parts := protonDriveMetadataParts(remainder)
	i := 0
	for i < len(parts) && isDecimalString(parts[i]) {
		suffix += "." + parts[i]
		i++
	}
	return suffix, parts[i:]
}

func protonDriveJoinAppVersion(appVersion, suffix string, metadata []string) string {
	version := appVersion + suffix
	if len(metadata) != 0 {
		version += "+" + strings.Join(metadata, ".")
	}
	return version
}

func isDecimalString(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// connect logs in to Proton Drive
func connect(ctx context.Context, opt *Options, m configmap.Mapper) (*sdk.Client, error) {
	appVersion := opt.AppVersion
	if appVersion == "" {
		appVersion = protonDriveAppVersionFromRcloneVersion(fs.Version)
	}
	return sdk.New(ctx, sdk.Options{
		Username:        opt.Username,
		Password:        opt.Password,
		MailboxPassword: opt.MailboxPassword,
		TwoFactorCode: func() (string, error) {
			if opt.TwoFA != "" || opt.OtpSecretKey == "" {
				return opt.TwoFA, nil
			}
			code, err := totp.GenerateCode(opt.OtpSecretKey, time.Now())
			if err != nil {
				return "", fmt.Errorf("couldn't generate 2FA code: %w", err)
			}
			return code, nil
		},
		AppVersion:      appVersion,
		Transport:       newTransport(ctx),
		NoCache:         !opt.EnableCaching,
		MaxTimer:        maxTimer,
		LoadCredentials: func() sdk.Credentials { return getCredentials(m) },
		SaveCredentials: func(creds sdk.Credentials) { setCredentials(m, creds) },
	})
}

// The SDK keeps its cache up to date with the changes it makes itself, so
// everything which uses the same remote has to share one.
var (
	drivesMu sync.Mutex
	drives   = map[string]*sharedDrive{}
)

type sharedDrive struct {
	client *sdk.Client
	refs   int
}

// getDrive returns the connection for key, using connect if there is none yet.
// It must be released with releaseDrive.
func getDrive(key string, connect func() (*sdk.Client, error)) (*sdk.Client, error) {
	drivesMu.Lock()
	defer drivesMu.Unlock()
	if d := drives[key]; d != nil {
		d.refs++
		return d.client, nil
	}
	client, err := connect()
	if err != nil {
		return nil, err
	}
	drives[key] = &sharedDrive{client: client, refs: 1}
	return client, nil
}

// releaseDrive closes the connection for key if this was its last use
func releaseDrive(key string) {
	drivesMu.Lock()
	defer drivesMu.Unlock()
	d := drives[key]
	if d.refs--; d.refs == 0 {
		delete(drives, key)
		d.client.Close()
	}
}

// NewFs constructs an Fs from the path, container:path
func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	// Parse config into Options struct
	opt := new(Options)
	err := configstruct.Set(m, opt)
	if err != nil {
		return nil, err
	}
	for _, password := range []struct {
		name  string
		value *string
	}{
		{"password", &opt.Password},
		{"mailbox password", &opt.MailboxPassword},
		{"OTP secret key", &opt.OtpSecretKey},
	} {
		if *password.value == "" {
			continue
		}
		if *password.value, err = obscure.Reveal(*password.value); err != nil {
			return nil, fmt.Errorf("couldn't decrypt %s: %w", password.name, err)
		}
	}

	f := &Fs{
		name: name,
		root: strings.Trim(root, "/"),
		opt:  *opt,
	}
	f.key = fmt.Sprintf("%s\x00%+v", name, *opt)
	f.drive, err = getDrive(f.key, func() (*sdk.Client, error) { return connect(ctx, opt, m) })
	if err != nil {
		return nil, fmt.Errorf("couldn't connect to Proton Drive: %w", err)
	}
	f.features = (&fs.Features{
		ReadMimeType:            true,
		CanHaveEmptyDirectories: true,
		// The SDK downloads several blocks at a time already, and only
		// verifies the signature of files which are read in one go.
		NoMultiThreading: true,
	}).Fill(ctx, f)

	f.dirCache = dircache.New(f.sanitizePath(f.root), f.drive.Root().UID, f)
	err = f.findRoot(ctx)
	if err != nil && err != fs.ErrorIsFile {
		_ = f.Shutdown(ctx)
		return nil, err
	}
	return f, err
}

// findRoot finds the root directory. If the root is a file it changes the
// root to its parent and returns fs.ErrorIsFile.
func (f *Fs) findRoot(ctx context.Context) error {
	err := f.dirCache.FindRoot(ctx, false)
	if err == nil {
		return nil
	}
	if err != fs.ErrorDirNotFound {
		return fmt.Errorf("couldn't find the root directory: %w", err)
	}
	parent, leaf := dircache.SplitPath(f.sanitizePath(f.root))
	parentCache := dircache.New(parent, f.drive.Root().UID, f)
	parentID, err := parentCache.RootID(ctx, false)
	if err == fs.ErrorDirNotFound {
		return nil
	} else if err != nil {
		return err
	}
	node, err := f.lookup(ctx, parentID, leaf)
	if err != nil {
		return err
	}
	if node == nil || node.Type != sdk.TypeFile {
		return nil
	}
	f.dirCache = parentCache
	f.root = f.opt.Enc.ToStandardPath(parent)
	return fs.ErrorIsFile
}

//------------------------------------------------------------------------------

// Shutdown closes the connection if no other Fs uses it
func (f *Fs) Shutdown(ctx context.Context) error {
	f.shutdownOnce.Do(func() { releaseDrive(f.key) })
	return nil
}

// CleanUp deletes all files currently in trash
func (f *Fs) CleanUp(ctx context.Context) error {
	return f.drive.EmptyTrash(ctx)
}

// listNodes returns the nodes in the folder uid
func (f *Fs) listNodes(ctx context.Context, uid string) ([]*sdk.Node, error) {
	nodes, err := f.drive.List(ctx, uid)
	if sdk.IsNotFound(err) {
		return nil, fs.ErrorDirNotFound
	} else if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(nodes, func(node *sdk.Node) bool {
		if node.Error == "" {
			return false
		}
		err := fmt.Errorf("can't decrypt the name of %s: %s", node.UID, node.Error)
		fs.Errorf(f, "%v", fs.CountError(ctx, err))
		return true
	}), nil
}

// lookup returns the node called name in the folder uid, or nil
//
// Names are encrypted, so the only way to find one is to list the folder.
func (f *Fs) lookup(ctx context.Context, uid, name string) (*sdk.Node, error) {
	nodes, err := f.listNodes(ctx, uid)
	if err != nil {
		return nil, err
	}
	for _, node := range nodes {
		if node.Name == name {
			return node, nil
		}
	}
	return nil, nil
}

// newObject returns an Object for a node, which must be a file
func (f *Fs) newObject(remote string, node *sdk.Node) *Object {
	return &Object{fs: f, remote: remote, node: node}
}

// NewObject finds the Object at remote.  If it can't be found
// it returns the error ErrorObjectNotFound.
//
// If remote points to a directory then it should return
// ErrorIsDir if possible without doing any extra work,
// otherwise ErrorObjectNotFound.
func (f *Fs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	leaf, directoryID, err := f.dirCache.FindPath(ctx, f.sanitizePath(remote), false)
	if err == fs.ErrorDirNotFound {
		return nil, fs.ErrorObjectNotFound
	} else if err != nil {
		return nil, err
	}
	node, err := f.lookup(ctx, directoryID, leaf)
	if err == fs.ErrorDirNotFound {
		return nil, fs.ErrorObjectNotFound
	} else if err != nil {
		return nil, err
	}
	switch {
	case node == nil:
		return nil, fs.ErrorObjectNotFound
	case node.Type == sdk.TypeFolder:
		return nil, fs.ErrorIsDir
	case node.Type != sdk.TypeFile:
		return nil, fs.ErrorObjectNotFound
	}
	return f.newObject(remote, node), nil
}

// List the objects and directories in dir into entries.  The
// entries can be returned in any order but should be for a
// complete directory.
//
// dir should be "" to list the root, and should not have
// trailing slashes.
//
// This should return ErrDirNotFound if the directory isn't
// found.
func (f *Fs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	directoryID, err := f.dirCache.FindDir(ctx, f.sanitizePath(dir), false)
	if err != nil {
		return nil, err
	}
	nodes, err := f.listNodes(ctx, directoryID)
	if err != nil {
		return nil, err
	}
	entries := make(fs.DirEntries, 0, len(nodes))
	for _, node := range nodes {
		remote := f.join(dir, node.Name)
		switch node.Type {
		case sdk.TypeFolder:
			f.dirCache.Put(path.Join(f.sanitizePath(dir), node.Name), node.UID)
			entries = append(entries, fs.NewDir(remote, node.Modified).SetID(node.UID).SetParentID(directoryID))
		case sdk.TypeFile:
			entries = append(entries, f.newObject(remote, node))
		default:
			fs.Debugf(remote, "Ignoring unsupported type %q", node.Type)
		}
	}
	return entries, nil
}

// FindLeaf finds a directory of name leaf in the folder with ID pathID
//
// This should be implemented by the backend and will be called by the
// dircache package when appropriate.
func (f *Fs) FindLeaf(ctx context.Context, pathID, leaf string) (string, bool, error) {
	node, err := f.lookup(ctx, pathID, leaf)
	if err != nil || node == nil || node.Type != sdk.TypeFolder {
		return "", false, err
	}
	return node.UID, true, nil
}

// CreateDir makes a directory with pathID as parent and name leaf
//
// This should be implemented by the backend and will be called by the
// dircache package when appropriate.
func (f *Fs) CreateDir(ctx context.Context, pathID, leaf string) (string, error) {
	node, err := f.drive.CreateFolder(ctx, pathID, leaf)
	if sdk.IsAlreadyExists(err) {
		// Something else may have made it in the meantime
		if id, found, findErr := f.FindLeaf(ctx, pathID, leaf); findErr == nil && found {
			return id, nil
		}
	}
	if err != nil {
		return "", err
	}
	return node.UID, nil
}

// upload uploads in to the file leaf in the folder directoryID, as a new
// revision of existing if that isn't nil
func (f *Fs) upload(ctx context.Context, in io.Reader, src fs.ObjectInfo, directoryID, leaf string, existing *sdk.Node) (*sdk.Node, error) {
	hasher := sha1.New()
	counted := readers.NewCountingReader(io.TeeReader(in, hasher))
	node := &sdk.Node{
		ParentUID: directoryID,
		Name:      leaf,
		Type:      sdk.TypeFile,
		MediaType: fs.MimeType(ctx, src),
		Created:   time.Now(),
		Modified:  src.ModTime(ctx).Truncate(time.Second),
	}
	upload := sdk.Upload{
		MediaType:    node.MediaType,
		Size:         src.Size(),
		Modified:     node.Modified,
		ReplaceDraft: f.opt.ReplaceExistingDraft,
	}
	if existing == nil {
		upload.ParentUID, upload.Name = directoryID, leaf
	} else {
		upload.UID = existing.UID
		node.Created = existing.Created
		node.MediaType = existing.MediaType // a new revision keeps it
	}
	var err error
	node.UID, err = f.drive.Upload(ctx, counted, upload)
	if err != nil {
		var sdkErr *sdk.Error
		if errors.As(err, &sdkErr) && sdk.IsAlreadyExists(err) {
			if sdkErr.IsDraft {
				return nil, fmt.Errorf("a draft exists - usually this means a file is being uploaded at another client, or there was a failed upload attempt - see --protondrive-replace-existing-draft: %w", err)
			}
			return nil, fserrors.RetryError(err)
		}
		return nil, err
	}
	size := int64(counted.BytesRead())
	node.Size = &size
	node.SHA1 = hex.EncodeToString(hasher.Sum(nil))
	if !f.opt.ReportOriginalSize {
		// Only the server knows the size after encryption
		uploaded, err := f.drive.Get(ctx, node.UID)
		if err != nil {
			return nil, err
		}
		node.StorageSize = uploaded.StorageSize
	}
	return node, nil
}

// Put in to the remote path with the modTime given of the given size
//
// When called from outside an Fs by rclone, src.Size() will always be >= 0.
// But for unknown-sized objects (indicated by src.Size() == -1), Put should either
// return an error or upload it properly (rather than e.g. calling panic).
//
// May create the object even if it returns an error - if so
// will return the object and the error, otherwise will return
// nil and the error
func (f *Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	remote := src.Remote()
	leaf, directoryID, err := f.dirCache.FindPath(ctx, f.sanitizePath(remote), true)
	if err != nil {
		return nil, err
	}
	// This saves listing the folder for every new file
	available, err := f.drive.IsNameAvailable(ctx, directoryID, leaf)
	if err != nil {
		return nil, err
	}
	var existing *sdk.Node
	if !available {
		if existing, err = f.lookup(ctx, directoryID, leaf); err != nil {
			return nil, err
		}
		if existing != nil && existing.Type != sdk.TypeFile {
			return nil, fs.ErrorIsDir
		}
	}
	node, err := f.upload(ctx, in, src, directoryID, leaf, existing)
	if err != nil {
		return nil, err
	}
	return f.newObject(remote, node), nil
}

// PutStream uploads to the remote path with the modTime given of indeterminate size
func (f *Fs) PutStream(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	return f.Put(ctx, in, src, options...)
}

// Mkdir makes the directory (container, bucket)
//
// Shouldn't return an error if it already exists
func (f *Fs) Mkdir(ctx context.Context, dir string) error {
	_, err := f.dirCache.FindDir(ctx, f.sanitizePath(dir), true)
	return err
}

// Rmdir removes the directory (container, bucket) if empty
//
// Return an error if it doesn't exist or isn't empty
func (f *Fs) Rmdir(ctx context.Context, dir string) error {
	return f.purge(ctx, dir, true)
}

// purge moves dir to the trash
func (f *Fs) purge(ctx context.Context, dir string, onlyIfEmpty bool) error {
	if path.Join(f.root, dir) == "" {
		return errCanNotPurgeRootDirectory
	}
	directoryID, err := f.dirCache.FindDir(ctx, f.sanitizePath(dir), false)
	if err != nil {
		return err
	}
	if onlyIfEmpty {
		empty, err := f.drive.IsEmpty(ctx, directoryID)
		if err != nil {
			return err
		}
		if !empty {
			return fs.ErrorDirectoryNotEmpty
		}
	}
	if err := f.drive.Trash(ctx, directoryID); err != nil {
		return err
	}
	f.dirCache.FlushDir(f.sanitizePath(dir))
	return nil
}

// Precision of the ModTimes in this Fs
func (f *Fs) Precision() time.Duration {
	return time.Second
}

// DirCacheFlush an optional interface to flush internal directory cache
// DirCacheFlush resets the directory cache - used in testing
// as an optional interface
func (f *Fs) DirCacheFlush() {
	f.dirCache.ResetRoot()
}

// Hashes returns the supported hash types of the filesystem
func (f *Fs) Hashes() hash.Set {
	return hash.Set(hash.SHA1)
}

// About gets quota information
func (f *Fs) About(ctx context.Context) (*fs.Usage, error) {
	total, used, err := f.drive.Usage(ctx)
	if err != nil {
		return nil, err
	}
	free := total - used
	return &fs.Usage{
		Total: &total,
		Used:  &used,
		Free:  &free,
	}, nil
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

// Hash returns the hashes of an object
func (o *Object) Hash(ctx context.Context, t hash.Type) (string, error) {
	if t != hash.SHA1 {
		return "", hash.ErrUnsupported
	}
	return strings.ToLower(o.node.SHA1), nil
}

// isDocument returns whether this is a Proton Docs file, which has no content
// that can be downloaded
func (o *Object) isDocument() bool {
	return strings.HasPrefix(o.node.MediaType, "application/vnd.proton.")
}

// Size returns the size of an object in bytes
func (o *Object) Size() int64 {
	switch {
	case o.isDocument():
		return -1
	case !o.fs.opt.ReportOriginalSize:
		return o.node.StorageSize
	case o.node.Size == nil:
		return -1
	}
	return *o.node.Size
}

// ModTime returns the modification time of the object
func (o *Object) ModTime(ctx context.Context) time.Time {
	return o.node.Modified
}

// SetModTime sets the modification time of the local fs object
func (o *Object) SetModTime(ctx context.Context, modTime time.Time) error {
	return fs.ErrorCantSetModTime
}

// Storable returns a boolean showing whether this object storable
func (o *Object) Storable() bool {
	return true
}

// Open opens the file for read.  Call Close() on the returned io.ReadCloser
func (o *Object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	if o.isDocument() {
		return nil, errors.New("can't download Proton Docs and Sheets, use a browser instead")
	}
	size := int64(-1)
	if o.node.Size != nil {
		size = *o.node.Size
	}
	fs.FixRangeOption(options, size)
	var offset, limit int64 = 0, -1
	for _, option := range options {
		switch x := option.(type) {
		case *fs.SeekOption:
			offset = x.Offset
		case *fs.RangeOption:
			offset, limit = x.Decode(size)
		default:
			if option.Mandatory() {
				fs.Logf(o, "Unsupported mandatory option: %v", option)
			}
		}
	}
	if size >= 0 && limit >= size-offset {
		limit = -1
	}
	if limit == 0 || size >= 0 && offset >= size && offset > 0 {
		return io.NopCloser(strings.NewReader("")), nil
	}
	return o.fs.drive.Download(ctx, o.node.UID, offset, limit), nil
}

// Update in to the object with the modTime given of the given size
//
// When called from outside an Fs by rclone, src.Size() will always be >= 0.
// But for unknown-sized objects (indicated by src.Size() == -1), Upload should either
// return an error or update the object properly (rather than e.g. calling panic).
func (o *Object) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	node, err := o.fs.upload(ctx, in, src, o.node.ParentUID, o.node.Name, o.node)
	if err != nil {
		return err
	}
	o.node = node
	return nil
}

// Remove an object
func (o *Object) Remove(ctx context.Context) error {
	return o.fs.drive.Trash(ctx, o.node.UID)
}

// ID returns the ID of the Object if known, or "" if not
func (o *Object) ID() string {
	return o.node.UID
}

// ParentID returns the ID of the parent directory if known, or "" if not
func (o *Object) ParentID() string {
	return o.node.ParentUID
}

// MimeType of an Object if known, "" otherwise
func (o *Object) MimeType(ctx context.Context) string {
	return o.node.MediaType
}

// Purge all files in the directory specified
//
// Implement this if you have a way of deleting all the files
// quicker than just running Remove() on the result of List()
//
// Return an error if it doesn't exist
func (f *Fs) Purge(ctx context.Context, dir string) error {
	return f.purge(ctx, dir, false)
}

// Disconnect the current user
func (f *Fs) Disconnect(ctx context.Context) error {
	return f.drive.Logout(ctx)
}

// errExists is returned by relocate if there is something at the destination
var errExists = errors.New("destination exists")

// relocate moves a node to parentUID and gives it the name name
//
// This takes two requests if both change. If the second fails it undoes the
// first.
func (f *Fs) relocate(ctx context.Context, uid, parentUID, name string) (*sdk.Node, error) {
	old, err := f.drive.Get(ctx, uid)
	if err != nil {
		return nil, err
	}
	rename := func(ctx context.Context, name string) error { return f.drive.Rename(ctx, uid, name) }
	move := func(ctx context.Context, parentUID string) error { return f.drive.Move(ctx, uid, parentUID) }
	type step struct {
		do, undo func(ctx context.Context) error
	}
	var steps []step
	if old.Name != name {
		steps = append(steps, step{
			do:   func(ctx context.Context) error { return rename(ctx, name) },
			undo: func(ctx context.Context) error { return rename(ctx, old.Name) },
		})
	}
	if old.ParentUID != parentUID {
		steps = append(steps, step{
			do:   func(ctx context.Context) error { return move(ctx, parentUID) },
			undo: func(ctx context.Context) error { return move(ctx, old.ParentUID) },
		})
	}
	if len(steps) > 0 {
		err = steps[0].do(ctx)
	}
	if len(steps) > 1 {
		if sdk.IsAlreadyExists(err) {
			// The old folder has something called name but the new
			// folder may not have anything with the old name
			slices.Reverse(steps)
			err = steps[0].do(ctx)
		}
		if err == nil {
			if err = steps[1].do(ctx); err != nil {
				if undoErr := steps[0].undo(context.WithoutCancel(ctx)); undoErr != nil {
					fs.Errorf(f, "Failed to undo move of %q: %v", old.Name, undoErr)
				}
			}
		}
	}
	if err != nil {
		if sdk.IsAlreadyExists(err) {
			return nil, errExists
		}
		return nil, err
	}
	node := *old
	node.ParentUID, node.Name = parentUID, name
	return &node, nil
}

// Move src to this remote using server-side move operations.
//
// This is stored with the remote path given.
//
// It returns the destination Object and a possible error.
//
// Will only be called if src.Fs().Name() == f.Name()
//
// If it isn't possible then return fs.ErrorCantMove
func (f *Fs) Move(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	srcObj, ok := src.(*Object)
	if !ok {
		fs.Debugf(src, "Can't move - not same remote")
		return nil, fs.ErrorCantMove
	}
	leaf, directoryID, err := f.dirCache.FindPath(ctx, f.sanitizePath(remote), true)
	if err != nil {
		return nil, err
	}
	node, err := f.relocate(ctx, srcObj.node.UID, directoryID, leaf)
	if err == errExists {
		fs.Debugf(src, "Can't move - %q exists", remote)
		return nil, fs.ErrorCantMove
	} else if err != nil {
		return nil, err
	}
	return f.newObject(remote, node), nil
}

// Copy src to this remote using server-side copy operations.
//
// This is stored with the remote path given.
//
// It returns the destination Object and a possible error.
//
// Will only be called if src.Fs().Name() == f.Name()
//
// If it isn't possible then return fs.ErrorCantCopy
func (f *Fs) Copy(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	srcObj, ok := src.(*Object)
	if !ok {
		fs.Debugf(src, "Can't copy - not same remote")
		return nil, fs.ErrorCantCopy
	}
	leaf, directoryID, err := f.dirCache.FindPath(ctx, f.sanitizePath(remote), true)
	if err != nil {
		return nil, err
	}
	uid, err := f.drive.Copy(ctx, srcObj.node.UID, directoryID, leaf)
	if sdk.IsAlreadyExists(err) {
		// Uploading makes a new revision, which keeps the old content
		fs.Debugf(src, "Can't copy - %q exists", remote)
		return nil, fs.ErrorCantCopy
	} else if err != nil {
		return nil, err
	}
	node := *srcObj.node
	node.UID, node.ParentUID, node.Name = uid, directoryID, leaf
	return f.newObject(remote, &node), nil
}

// DirMove moves src, srcRemote to this remote at dstRemote
// using server-side move operations.
//
// Will only be called if src.Fs().Name() == f.Name()
//
// If it isn't possible then return fs.ErrorCantDirMove
//
// If destination exists then return fs.ErrorDirExists
func (f *Fs) DirMove(ctx context.Context, src fs.Fs, srcRemote, dstRemote string) error {
	srcFs, ok := src.(*Fs)
	if !ok {
		fs.Debugf(src, "Can't move directory - not same remote")
		return fs.ErrorCantDirMove
	}
	srcID, _, _, dstDirectoryID, dstLeaf, err := f.dirCache.DirMove(ctx, srcFs.dirCache, f.sanitizePath(srcFs.root), f.sanitizePath(srcRemote), f.sanitizePath(f.root), f.sanitizePath(dstRemote))
	if err != nil {
		return err
	}
	_, err = f.relocate(ctx, srcID, dstDirectoryID, dstLeaf)
	if err == errExists {
		return fs.ErrorCantDirMove
	} else if err != nil {
		return err
	}
	srcFs.dirCache.FlushDir(f.sanitizePath(srcRemote))
	return nil
}

// Check the interfaces are satisfied
var (
	_ fs.Fs              = (*Fs)(nil)
	_ fs.Mover           = (*Fs)(nil)
	_ fs.DirMover        = (*Fs)(nil)
	_ fs.Copier          = (*Fs)(nil)
	_ fs.Purger          = (*Fs)(nil)
	_ fs.PutStreamer     = (*Fs)(nil)
	_ fs.CleanUpper      = (*Fs)(nil)
	_ fs.Disconnecter    = (*Fs)(nil)
	_ fs.Shutdowner      = (*Fs)(nil)
	_ fs.DirCacheFlusher = (*Fs)(nil)
	_ fs.Abouter         = (*Fs)(nil)
	_ fs.Object          = (*Object)(nil)
	_ fs.MimeTyper       = (*Object)(nil)
	_ fs.IDer            = (*Object)(nil)
	_ fs.ParentIDer      = (*Object)(nil)
)
