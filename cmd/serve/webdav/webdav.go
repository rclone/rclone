// Package webdav implements a WebDAV server backed by rclone VFS
package webdav

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	chi "github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/rclone/rclone/cmd"
	cmdserve "github.com/rclone/rclone/cmd/serve"
	"github.com/rclone/rclone/cmd/serve/proxy"
	"github.com/rclone/rclone/cmd/serve/proxy/proxyflags"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/flags"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/rc"
	libhttp "github.com/rclone/rclone/lib/http"
	"github.com/rclone/rclone/lib/http/serve"
	"github.com/rclone/rclone/lib/systemd"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/rclone/rclone/vfs/vfsflags"
	"github.com/spf13/cobra"
	"golang.org/x/net/webdav"
)

// OptionsInfo describes the Options in use
var OptionsInfo = fs.Options{{
	Name:    "etag_hash",
	Default: "",
	Help:    "Which hash to use for the ETag, or auto or blank for off",
}, {
	Name:    "disable_dir_list",
	Default: false,
	Help:    "Disable HTML directory list on GET request for a directory",
}, {
	Name:    "disable_zip",
	Default: false,
	Help:    "Disable zip download of directories",
}}.
	Add(libhttp.ConfigInfo).
	Add(libhttp.AuthConfigInfo).
	Add(libhttp.TemplateConfigInfo)

// Options required for http server
type Options struct {
	Auth           libhttp.AuthConfig
	HTTP           libhttp.Config
	Template       libhttp.TemplateConfig
	EtagHash       string `config:"etag_hash"`
	DisableDirList bool   `config:"disable_dir_list"`
	DisableZip     bool   `config:"disable_zip"`
}

// Opt is options set by command line flags
var Opt Options

// flagPrefix is the prefix used to uniquely identify command line flags.
// It is intentionally empty for this package.
const flagPrefix = ""

func init() {
	fs.RegisterGlobalOptions(fs.OptionsInfo{Name: "webdav", Opt: &Opt, Options: OptionsInfo})
	flagSet := Command.Flags()
	flags.AddFlagsFromOptions(flagSet, "", OptionsInfo)
	vfsflags.AddFlags(flagSet)
	proxyflags.AddFlags(flagSet)
	cmdserve.Command.AddCommand(Command)
	cmdserve.AddRc("webdav", func(ctx context.Context, f fs.Fs, in rc.Params) (cmdserve.Handle, error) {
		// Read VFS Opts
		var vfsOpt = vfscommon.Opt // set default opts
		err := rc.ParseOptions(in, "vfsOpt", &vfsOpt)
		if err != nil {
			return nil, err
		}
		// Read Proxy Opts
		var proxyOpt = proxy.Opt // set default opts
		err = rc.ParseOptions(in, "proxyOpt", &proxyOpt)
		if err != nil {
			return nil, err
		}
		// Read opts
		var opt = Opt // set default opts
		err = rc.ParseOptions(in, "opt", &opt)
		if err != nil {
			return nil, err
		}
		// Create server
		return newWebDAV(ctx, f, &opt, &vfsOpt, &proxyOpt)
	})
}

// Command definition for cobra
var Command = &cobra.Command{
	Use:   "webdav remote:path",
	Short: `Serve remote:path over WebDAV.`,
	Long: `Run a basic WebDAV server to serve a remote over HTTP via the
WebDAV protocol. This can be viewed with a WebDAV client, through a web
browser, or you can make a remote of type WebDAV to read and write it.

### WebDAV options

#### --etag-hash

This controls the ETag header.  Without this flag the ETag will be
based on the ModTime and Size of the object.

If this flag is set to "auto" then rclone will choose the first
supported hash on the backend or you can use a named hash such as
"MD5" or "SHA-1". Use the [hashsum](/commands/rclone_hashsum/) command
to see the full list.

### Gzip compression

The server will compress certain response bodies (text and XML, including
WebDAV PROPFIND responses) using gzip when the client advertises gzip
support via the ` + "`Accept-Encoding: gzip`" + ` request header. This reduces
bandwidth usage.

### Access WebDAV on Windows

WebDAV shared folder can be mapped as a drive on Windows, however the default
settings prevent it. Windows will fail to connect to the server using insecure
Basic authentication. It will not even display any login dialog. Windows
requires SSL / HTTPS connection to be used with Basic. If you try to connect
via Add Network Location Wizard you will get the following error:
"The folder you entered does not appear to be valid. Please choose another".
However, you still can connect if you set the following registry key on a
client machine:
` + "`HKEY_LOCAL_MACHINE\\SYSTEM\\CurrentControlSet\\Services\\WebClient\\Parameters\\BasicAuthLevel`" + `
to 2. The BasicAuthLevel can be set to the following values:

` + "```text" + `
0 - Basic authentication disabled
1 - Basic authentication enabled for SSL connections only
2 - Basic authentication enabled for SSL connections and for non-SSL connections
` + "```" + `

If required, increase the FileSizeLimitInBytes to a higher value.
Navigate to the Services interface, then restart the WebClient service.

### Access Office applications on WebDAV

Navigate to following registry
` + "`HKEY_CURRENT_USER\\Software\\Microsoft\\Office\\[14.0/15.0/16.0]\\Common\\Internet`" + `
Create a new DWORD BasicAuthLevel with value 2.

` + "```text" + `
0 - Basic authentication disabled
1 - Basic authentication enabled for SSL connections only
2 - Basic authentication enabled for SSL and for non-SSL connections
` + "```" + `

<https://learn.microsoft.com/en-us/office/troubleshoot/powerpoint/office-opens-blank-from-sharepoint>

### Serving over a unix socket

You can serve the webdav on a unix socket like this:

` + "```console" + `
rclone serve webdav --addr unix:///tmp/my.socket remote:path
` + "```" + `

and connect to it like this using rclone and the webdav backend:

` + "```console" + `
rclone --webdav-unix-socket /tmp/my.socket --webdav-url http://localhost lsf :webdav:
` + "```" + `

Note that there is no authentication on http protocol - this is expected to be
done by the permissions on the socket.

### Symlinks / Junction points

The webdav protocol does not support symlinks or junction points and
by default rclone will skip them completely.

You can use ` + "`-L`" + ` to get rclone to follow symlinks or you can
use ` + "`--local-links`" + ` to make rclone show ` + "`.rclonelink`" + `
files in place of the symlinks.

**NB** Do not use ` + "`--links`" + ` as since v1.69 this applies to
the VFS layer too, use ` + "`--local-links`" + ` which only applies to
the local backend only.

` + strings.TrimSpace(libhttp.Help(flagPrefix)+libhttp.TemplateHelp(flagPrefix)+libhttp.AuthHelp(flagPrefix)+vfs.Help()+proxy.Help),
	Annotations: map[string]string{
		"versionIntroduced": "v1.39",
		"groups":            "Filter",
	},
	RunE: func(command *cobra.Command, args []string) error {
		var f fs.Fs
		if proxy.Opt.AuthProxy == "" {
			cmd.CheckArgs(1, 1, command, args)
			f = cmd.NewFsSrc(args)
		} else {
			cmd.CheckArgs(0, 0, command, args)
		}
		cmd.Run(false, false, command, func() error {
			s, err := newWebDAV(context.Background(), f, &Opt, &vfscommon.Opt, &proxy.Opt)
			if err != nil {
				return err
			}
			defer systemd.Notify()()
			return s.Serve()
		})
		return nil
	},
}

// WebDAV is a webdav.FileSystem interface
//
// A FileSystem implements access to a collection of named files. The elements
// in a file path are separated by slash ('/', U+002F) characters, regardless
// of host operating system convention.
//
// Each method has the same semantics as the os package's function of the same
// name.
//
// Note that the os.Rename documentation says that "OS-specific restrictions
// might apply". In particular, whether or not renaming a file or directory
// overwriting another existing file or directory is an error is OS-dependent.
type WebDAV struct {
	server        *libhttp.Server
	opt           Options
	f             fs.Fs
	provider      *proxy.Provider
	webdavhandler *webdav.Handler
	ctx           context.Context // for global config
	etagHashType  hash.Type

	// With an auth proxy each user gets their own handler so that
	// locks are kept apart as the users' files are.
	userHandlersMu sync.Mutex
	userHandlers   map[string]*webdav.Handler
}

func webDAVCompressMiddleware() func(http.Handler) http.Handler {
	compress := middleware.Compress(5, "text/*", "application/xml")
	return func(next http.Handler) http.Handler {
		compressedNext := compress(next)
		return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Range") != "" {
				next.ServeHTTP(rw, r)
				return
			}
			compressedNext.ServeHTTP(rw, r)
		})
	}
}

// check interface
var _ webdav.FileSystem = (*WebDAV)(nil)

// Make a new WebDAV to serve the remote
func newWebDAV(ctx context.Context, f fs.Fs, opt *Options, vfsOpt *vfscommon.Options, proxyOpt *proxy.Options) (_ *WebDAV, err error) {
	w := &WebDAV{
		f:            f,
		ctx:          ctx,
		opt:          *opt,
		provider:     proxy.NewProvider(ctx, f, vfsOpt, proxyOpt),
		etagHashType: hash.None,
		userHandlers: make(map[string]*webdav.Handler),
	}
	defer func() {
		if err != nil {
			w.provider.Shutdown()
		}
	}()

	if opt.EtagHash == "auto" {
		w.etagHashType = f.Hashes().GetOne()
	} else if opt.EtagHash != "" {
		err := w.etagHashType.Set(opt.EtagHash)
		if err != nil {
			return nil, err
		}
	}
	if w.etagHashType != hash.None {
		fs.Debugf(f, "Using hash %v for ETag", w.etagHashType)
	}

	if w.provider.IsProxy() {
		w.opt.Auth.CustomAuthFn = w.auth
	}

	w.server, err = libhttp.NewServer(ctx,
		libhttp.WithConfig(w.opt.HTTP),
		libhttp.WithAuth(w.opt.Auth),
		libhttp.WithTemplate(w.opt.Template),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to init server: %w", err)
	}

	// Make sure BaseURL starts with a / and doesn't end with one
	w.opt.HTTP.BaseURL = "/" + strings.Trim(w.opt.HTTP.BaseURL, "/")

	webdavHandler := &webdav.Handler{
		Prefix:     w.opt.HTTP.BaseURL,
		FileSystem: w,
		LockSystem: webdav.NewMemLS(),
		Logger:     w.logRequest, // FIXME
	}
	w.webdavhandler = webdavHandler

	router := w.server.Router()
	router.Use(
		w.provider.HoldVFS,
		webDAVCompressMiddleware(),
		middleware.SetHeader("Accept-Ranges", "bytes"),
		middleware.SetHeader("Server", "rclone/"+fs.Version),
	)

	router.Handle("/*", w)

	// Webdav only methods not defined in chi
	methods := []string{
		"COPY",      // Copies the resource.
		"LOCK",      // Locks the resource.
		"MKCOL",     // Creates the collection specified.
		"MOVE",      // Moves the resource.
		"PROPFIND",  // Performs a property find on the server.
		"PROPPATCH", // Sets or removes properties on the server.
		"UNLOCK",    // Unlocks the resource.
	}
	for _, method := range methods {
		chi.RegisterMethod(method)
		router.Method(method, "/*", w)
	}

	return w, nil
}

// handler returns the webdav handler for the backend serving the request.
//
// When using an auth proxy each backend gets its own lock system, as
// lock names and tokens from one user's backend must not apply to
// another's.
func (w *WebDAV) handler(r *http.Request) *webdav.Handler {
	if !w.provider.IsProxy() {
		return w.webdavhandler
	}
	VFS, err := w.getVFS(r.Context())
	if err != nil {
		// No locks can be kept without a VFS as every file
		// operation will fail, so the shared handler is safe here.
		return w.webdavhandler
	}
	// The proxy names the backend after the user, credentials and
	// client IP, so this is stable across VFS cache expiry.
	key := fs.ConfigString(VFS.Fs())
	w.userHandlersMu.Lock()
	defer w.userHandlersMu.Unlock()
	h := w.userHandlers[key]
	if h == nil {
		h = &webdav.Handler{
			Prefix:     w.webdavhandler.Prefix,
			FileSystem: w.webdavhandler.FileSystem,
			LockSystem: webdav.NewMemLS(),
			Logger:     w.webdavhandler.Logger,
		}
		w.userHandlers[key] = h
	}
	return h
}

// Gets the VFS in use for this request
func (w *WebDAV) getVFS(ctx context.Context) (VFS *vfs.VFS, err error) {
	return w.provider.Get(ctx)
}

// auth does proxy authorization
func (w *WebDAV) auth(r *http.Request, user, pass string) (value any, err error) {
	VFS, _, err := w.provider.Proxy().Call(user, pass, false, r.RemoteAddr)
	if err != nil {
		return nil, err
	}
	return VFS, err
}

type webdavRW struct {
	http.ResponseWriter
	status  int
	method  string
	pending bool
}

// x/net/webdav reports the underlying error to Logger after writing its
// generic error response. Delay only those errors and the first GET byte.
func (rw *webdavRW) WriteHeader(status int) {
	rw.status = status
	switch rw.method {
	case "PUT":
		rw.pending = status == http.StatusMethodNotAllowed
	case "GET", "HEAD":
		rw.pending = status == http.StatusNotFound || (rw.method == "GET" && status >= 200 && status < 300)
	}
	if !rw.pending {
		rw.ResponseWriter.WriteHeader(status)
	}
}

func (rw *webdavRW) Write(p []byte) (int, error) {
	if rw.pending {
		if rw.status >= 400 {
			return len(p), nil
		}
		rw.pending = false
		rw.ResponseWriter.WriteHeader(rw.status)
	}
	return rw.ResponseWriter.Write(p)
}

func (rw *webdavRW) isSuccessfull() bool {
	return rw.status == 0 || (rw.status >= 200 && rw.status <= 299)
}

func (w *WebDAV) postprocess(r *http.Request, remote string) {
	// set modtime from requests, don't write to client because status is already written
	switch r.Method {
	case "COPY", "MOVE", "PUT":
		VFS, err := w.getVFS(r.Context())
		if err != nil {
			fs.Errorf(nil, "Failed to get VFS: %v", err)
			return
		}

		// Get the node
		node, err := VFS.Stat(remote)
		if err != nil {
			fs.Errorf(nil, "Failed to stat node: %v", err)
			return
		}

		mh := r.Header.Get("X-OC-Mtime")
		if mh != "" {
			modtimeUnix, err := strconv.ParseInt(mh, 10, 64)
			if err == nil {
				err = node.SetModTime(time.Unix(modtimeUnix, 0))
				if err != nil {
					fs.Errorf(nil, "Failed to set modtime: %v", err)
				}
			} else {
				fs.Errorf(nil, "Failed to parse modtime: %v", err)
			}
		}
	}
}

type webdavRequestResultKey struct{}

type webdavRequestResult struct {
	err        error
	readFailed atomic.Bool
}

func (w *WebDAV) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	var requestResult webdavRequestResult
	switch r.Method {
	case "PUT", "GET", "HEAD":
		r = r.WithContext(context.WithValue(r.Context(), webdavRequestResultKey{}, &requestResult))
	}
	urlPath := r.URL.Path
	err := checkPath(urlPath)
	// COPY and MOVE also take a path from the Destination header.
	//
	// The webdav handler strips the BaseURL from it as a string
	// prefix, turning "/base../x" into "../x", so check what is
	// left after doing the same.
	if err == nil && (r.Method == "COPY" || r.Method == "MOVE") {
		var u *url.URL
		u, err = url.Parse(r.Header.Get("Destination"))
		if err == nil {
			err = checkPath(strings.TrimPrefix(u.Path, w.opt.HTTP.BaseURL))
		}
	}
	if err != nil {
		fs.Infof(urlPath, "%s from %s rejected: %v", r.Method, r.RemoteAddr, err)
		http.Error(rw, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	isDir := strings.HasSuffix(urlPath, "/")
	remote := strings.Trim(urlPath, "/")
	if !w.opt.DisableDirList && (r.Method == "GET" || r.Method == "HEAD") && isDir {
		w.serveDir(rw, r, remote)
		return
	}
	// Work around bug in x/net/webdav which handles Overwrite incorrectly
	// See: https://github.com/golang/go/issues/66059
	// Remove when the above bug is fixed.
	if (r.Method == "COPY" || r.Method == "MOVE") && r.Header.Get("Overwrite") == "" {
		r.Header.Set("Overwrite", "T")
	}
	// Add URL Prefix back to path since webdavhandler needs to
	// return absolute references.
	r.URL.Path = w.opt.HTTP.BaseURL + r.URL.Path
	wrw := &webdavRW{ResponseWriter: rw, method: r.Method}
	w.handler(r).ServeHTTP(wrw, r)
	if wrw.pending {
		switch wrw.status {
		case http.StatusMethodNotAllowed:
			wrw.status = putCloseErrorStatus(requestResult.err)
		case http.StatusNotFound:
			wrw.status = readMetadataStatus(requestResult.err)
		default:
			if requestResult.readFailed.Load() {
				wrw.status = http.StatusBadGateway
				for _, key := range []string{"Content-Range", "ETag", "Last-Modified", "Accept-Ranges", "Content-Type"} {
					rw.Header().Del(key)
				}
			}
		}
		if wrw.status >= 400 {
			rw.Header().Del("Content-Length")
		}
		rw.WriteHeader(wrw.status)
		if wrw.status >= 400 && r.Method != "HEAD" {
			_, _ = io.WriteString(rw, http.StatusText(wrw.status))
		}
	}

	if wrw.isSuccessfull() {
		w.postprocess(r, remote)
	}
}

// x/net/webdav maps every PUT destination Close error to 405. Preserve a
// backend's sanitized HTTP status when it provides one, while keeping 405 for
// opaque errors.
func putCloseErrorStatus(err error) int {
	if errors.Is(err, os.ErrExist) {
		return http.StatusConflict
	}
	return backendHTTPStatus(err, http.StatusMethodNotAllowed)
}

// x/net/webdav reports every failed GET/HEAD OpenFile as 404. Preserve actual
// absence, but distinguish access failures and unavailable metadata.
func readMetadataStatus(err error) int {
	if err == nil || os.IsNotExist(err) || errors.Is(err, fs.ErrorObjectNotFound) || errors.Is(err, fs.ErrorDirNotFound) {
		return http.StatusNotFound
	}
	if errors.Is(err, fs.ErrorPermissionDenied) || os.IsPermission(err) {
		return http.StatusForbidden
	}
	return backendHTTPStatus(err, http.StatusInternalServerError)
}

func backendHTTPStatus(err error, fallback int) int {
	var statusError interface{ HTTPStatus() int }
	if errors.As(err, &statusError) {
		if status := statusError.HTTPStatus(); status >= 400 && status <= 599 {
			return status
		}
	}
	return fallback
}

// serveDir serves a directory index at dirRemote
// This is similar to serveDir in serve http.
func (w *WebDAV) serveDir(rw http.ResponseWriter, r *http.Request, dirRemote string) {
	ctx := r.Context()
	VFS, err := w.getVFS(r.Context())
	if err != nil {
		http.Error(rw, "Root directory not found", http.StatusNotFound)
		fs.Errorf(nil, "Failed to serve directory: %v", err)
		return
	}
	// List the directory
	node, err := VFS.Stat(dirRemote)
	if err == vfs.ENOENT {
		http.Error(rw, "Directory not found", http.StatusNotFound)
		return
	} else if err != nil {
		serve.Error(ctx, dirRemote, rw, "Failed to list directory", err)
		return
	}
	if !node.IsDir() {
		http.Error(rw, "Not a directory", http.StatusNotFound)
		return
	}
	dir := node.(*vfs.Dir)

	if r.URL.Query().Get("download") == "zip" && !w.opt.DisableZip {
		fs.Infof(dirRemote, "%s: Zipping directory", r.RemoteAddr)
		zipName := path.Base(dirRemote)
		if dirRemote == "" {
			zipName = "root"
		}
		rw.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": zipName + ".zip"}))
		rw.Header().Set("Content-Type", "application/zip")
		rw.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		err := vfs.CreateZip(ctx, dir, rw)
		if err != nil {
			serve.Error(ctx, dirRemote, rw, "Failed to create zip", err)
			return
		}
		return
	}

	dirEntries, err := dir.ReadDirAll()

	if err != nil {
		serve.Error(ctx, dirRemote, rw, "Failed to list directory", err)
		return
	}

	// Make the entries for display
	directory := serve.NewDirectory(dirRemote, w.server.HTMLTemplate())
	directory.DisableZip = w.opt.DisableZip
	for _, node := range dirEntries {
		if vfscommon.Opt.NoModTime {
			directory.AddHTMLEntry(node.Path(), node.IsDir(), node.Size(), time.Time{})
		} else {
			directory.AddHTMLEntry(node.Path(), node.IsDir(), node.Size(), node.ModTime().UTC())
		}
	}

	sortParm := r.URL.Query().Get("sort")
	orderParm := r.URL.Query().Get("order")
	directory.ProcessQueryParams(sortParm, orderParm)

	directory.Serve(rw, r)
}

// Serve HTTP until the server is shutdown
//
// Use s.Close() and s.Wait() to shutdown server
func (w *WebDAV) Serve() error {
	w.server.Serve()
	fs.Logf(w.f, "WebDav Server started on %s", w.server.URLs())
	w.server.Wait()
	return nil
}

// Addr returns the first address of the server
func (w *WebDAV) Addr() net.Addr {
	return w.server.Addr()
}

// Shutdown the server
func (w *WebDAV) Shutdown() error {
	err := w.server.Shutdown()
	w.provider.Shutdown()
	return err
}

// logRequest is called by the webdav module on every request
func (w *WebDAV) logRequest(r *http.Request, err error) {
	if result, ok := r.Context().Value(webdavRequestResultKey{}).(*webdavRequestResult); ok {
		result.err = err
	}
	fs.Infof(r.URL.Path, "%s from %s", r.Method, r.RemoteAddr)
}

// checkPath returns an error if the client supplied path name has a
// "." or ".." element. Such an element can't name anything inside
// the directory served, and the VFS refuses to make nodes with such
// names, so the request is rejected up front with a clear error.
//
// The elements are checked individually rather than the path compared
// with path.Clean because path.Clean can't resolve a leading ".." in
// a relative path and leaves it in place.
func checkPath(name string) error {
	for elem := range strings.SplitSeq(name, "/") {
		if elem == "." || elem == ".." {
			return fmt.Errorf("path %q has a %q element", name, elem)
		}
	}
	return nil
}

// Mkdir creates a directory
func (w *WebDAV) Mkdir(ctx context.Context, name string, perm os.FileMode) (err error) {
	// defer log.Trace(name, "perm=%v", perm)("err = %v", &err)
	VFS, err := w.getVFS(ctx)
	if err != nil {
		return err
	}
	return VFS.Mkdir(name, perm)
}

// OpenFile opens a file or a directory
func (w *WebDAV) OpenFile(ctx context.Context, name string, flags int, perm os.FileMode) (file webdav.File, err error) {
	// defer log.Trace(name, "flags=%v, perm=%v", flags, perm)("err = %v", &err)
	VFS, err := w.getVFS(ctx)
	if err != nil {
		return nil, err
	}
	f, err := VFS.OpenFile(name, flags, perm)
	if err != nil {
		return nil, err
	}
	return Handle{Handle: f, w: w, ctx: ctx}, nil
}

// RemoveAll removes a file or a directory and its contents
func (w *WebDAV) RemoveAll(ctx context.Context, name string) (err error) {
	// defer log.Trace(name, "")("err = %v", &err)
	VFS, err := w.getVFS(ctx)
	if err != nil {
		return err
	}
	node, err := VFS.Stat(name)
	if err != nil {
		return err
	}
	err = node.RemoveAll()
	if err != nil {
		return err
	}
	return nil
}

// Rename a file or a directory
func (w *WebDAV) Rename(ctx context.Context, oldName, newName string) (err error) {
	// defer log.Trace(oldName, "newName=%q", newName)("err = %v", &err)
	VFS, err := w.getVFS(ctx)
	if err != nil {
		return err
	}
	return VFS.Rename(oldName, newName)
}

// Stat returns info about the file or directory
func (w *WebDAV) Stat(ctx context.Context, name string) (fi os.FileInfo, err error) {
	// defer log.Trace(name, "")("fi=%+v, err = %v", &fi, &err)
	VFS, err := w.getVFS(ctx)
	if err != nil {
		return nil, err
	}
	fi, err = VFS.Stat(name)
	if err != nil {
		return nil, err
	}
	return FileInfo{FileInfo: fi, w: w}, nil
}

// Handle represents an open file
type Handle struct {
	vfs.Handle
	w   *WebDAV
	ctx context.Context
}

// Read records a failed GET before the first response byte is sent.
func (h Handle) Read(p []byte) (int, error) {
	n, err := h.Handle.Read(p)
	if err != nil && err != io.EOF {
		if result, ok := h.ctx.Value(webdavRequestResultKey{}).(*webdavRequestResult); ok {
			result.readFailed.Store(true)
		}
	}
	return n, err
}

// Readdir reads directory entries from the handle
func (h Handle) Readdir(count int) (fis []os.FileInfo, err error) {
	fis, err = h.Handle.Readdir(count)
	if err != nil {
		return nil, err
	}
	// Wrap each FileInfo
	for i := range fis {
		fis[i] = FileInfo{FileInfo: fis[i], w: h.w}
	}
	return fis, nil
}

// Stat the handle
func (h Handle) Stat() (fi os.FileInfo, err error) {
	fi, err = h.Handle.Stat()
	if err != nil {
		return nil, err
	}
	return FileInfo{FileInfo: fi, w: h.w}, nil
}

// DeadProps returns extra properties about the handle
func (h Handle) DeadProps() (map[xml.Name]webdav.Property, error) {
	var (
		xmlName    xml.Name
		property   webdav.Property
		properties = make(map[xml.Name]webdav.Property)
	)
	if h.w.etagHashType != hash.None {
		entry := h.Handle.Node().DirEntry()
		if o, ok := entry.(fs.Object); ok {
			hash, err := o.Hash(h.ctx, h.w.etagHashType)
			if err == nil {
				xmlName.Space = "http://owncloud.org/ns"
				xmlName.Local = "checksums"
				property.XMLName = xmlName
				property.InnerXML = append(property.InnerXML, "<checksum xmlns=\"http://owncloud.org/ns\">"...)
				property.InnerXML = append(property.InnerXML, strings.ToUpper(h.w.etagHashType.String())...)
				property.InnerXML = append(property.InnerXML, ':')
				property.InnerXML = append(property.InnerXML, hash...)
				property.InnerXML = append(property.InnerXML, "</checksum>"...)
				properties[xmlName] = property
			} else {
				fs.Errorf(nil, "failed to calculate hash: %v", err)
			}
		}
	}

	xmlName.Space = "DAV:"
	xmlName.Local = "lastmodified"
	property.XMLName = xmlName
	property.InnerXML = strconv.AppendInt(nil, h.Handle.Node().ModTime().Unix(), 10)
	properties[xmlName] = property

	return properties, nil
}

// Patch changes modtime of the underlying resources, it returns ok for all properties, the error is from setModtime if any
// FIXME does not check for invalid property and SetModTime error
func (h Handle) Patch(proppatches []webdav.Proppatch) ([]webdav.Propstat, error) {
	var (
		stat webdav.Propstat
		err  error
	)
	stat.Status = http.StatusOK
	for _, patch := range proppatches {
		for _, prop := range patch.Props {
			stat.Props = append(stat.Props, webdav.Property{XMLName: prop.XMLName})
			if prop.XMLName.Space == "DAV:" && prop.XMLName.Local == "lastmodified" {
				var modtimeUnix int64
				modtimeUnix, err = strconv.ParseInt(string(prop.InnerXML), 10, 64)
				if err == nil {
					err = h.Handle.Node().SetModTime(time.Unix(modtimeUnix, 0))
				}
			}
		}
	}
	return []webdav.Propstat{stat}, err
}

// FileInfo represents info about a file satisfying os.FileInfo and
// also some additional interfaces for webdav for ETag and ContentType
type FileInfo struct {
	os.FileInfo
	w *WebDAV
}

// ETag returns an ETag for the FileInfo
func (fi FileInfo) ETag(ctx context.Context) (etag string, err error) {
	// defer log.Trace(fi, "")("etag=%q, err=%v", &etag, &err)
	if fi.w.etagHashType == hash.None {
		return "", webdav.ErrNotImplemented
	}
	node, ok := (fi.FileInfo).(vfs.Node)
	if !ok {
		fs.Errorf(fi, "Expecting vfs.Node, got %T", fi.FileInfo)
		return "", webdav.ErrNotImplemented
	}
	entry := node.DirEntry()
	o, ok := entry.(fs.Object)
	if !ok {
		return "", webdav.ErrNotImplemented
	}
	hash, err := o.Hash(ctx, fi.w.etagHashType)
	if err != nil || hash == "" {
		return "", webdav.ErrNotImplemented
	}
	return `"` + hash + `"`, nil
}

// ContentType returns a content type for the FileInfo
func (fi FileInfo) ContentType(ctx context.Context) (contentType string, err error) {
	// defer log.Trace(fi, "")("etag=%q, err=%v", &contentType, &err)
	node, ok := (fi.FileInfo).(vfs.Node)
	if !ok {
		fs.Errorf(fi, "Expecting vfs.Node, got %T", fi.FileInfo)
		return "application/octet-stream", nil
	}
	entry := node.DirEntry() // can be nil
	switch x := entry.(type) {
	case fs.Object:
		return fs.MimeType(ctx, x), nil
	case fs.Directory:
		return "inode/directory", nil
	case nil:
		return mime.TypeByExtension(path.Ext(node.Name())), nil
	}
	fs.Errorf(fi, "Expecting fs.Object or fs.Directory, got %T", entry)
	return "application/octet-stream", nil
}
