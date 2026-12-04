// Package api provides functionality for interacting with the iCloud API
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/lib/rest"
)

const (
	baseEndpoint  = "https://www.icloud.com"
	setupEndpoint = "https://setup.icloud.com/setup/ws/1"
	authEndpoint  = "https://idmsa.apple.com/appleauth/auth"
)

type endpoints struct{ base, setup, auth string }

func endpointsForDomain(domain string) endpoints {
	if strings.EqualFold(domain, "iCloud.com.cn") {
		return endpoints{"https://www.icloud.com.cn", "https://setup.icloud.com.cn/setup/ws/1", "https://idmsa.apple.com.cn/appleauth/auth"}
	}
	return endpoints{baseEndpoint, setupEndpoint, authEndpoint}
}

// Webservice keys in AccountInfo.Webservices map
const (
	WsDrive  = "drivews"
	WsDocs   = "docws"
	WsPhotos = "ckdatabasews"
)

type sessionSave func(*Session)

// Client defines the client configuration
type Client struct {
	appleID             string
	password            string
	remoteName          string // rclone remote name, used for cache namespacing
	pcsWSKey            string // webservice key for PCS cookie scoping (e.g. WsDrive, WsPhotos)
	srv                 *rest.Client
	Session             *Session
	sessionSaveCallback sessionSave

	drive      *DriveService
	mu         sync.Mutex    // protects drive and Authenticate
	sessionGen atomic.Uint64 // counts sign-ins, so concurrent failures renew the session once
}

// New creates a new iCloud API client and initializes its HTTP session
// pcsWSKey scopes PCS cookie acquisition to the caller's webservice (WsDrive, WsPhotos);
// empty string skips PCS entirely
func New(appleID, password, trustToken string, clientID string, cookies []*http.Cookie, sessionSaveCallback sessionSave, remoteName string, pcsWSKey string) (*Client, error) {
	icloud := &Client{
		appleID:             strings.ToLower(appleID), // Apple SRP requires lowercase in client-side proof
		password:            password,
		remoteName:          filepath.Base(remoteName),
		pcsWSKey:            pcsWSKey,
		srv:                 rest.NewClient(fshttp.NewClient(context.Background())),
		Session:             NewSession(),
		sessionSaveCallback: sessionSaveCallback,
	}

	icloud.Session.TrustToken = trustToken
	icloud.Session.Cookies = cookies
	icloud.Session.ClientID = clientID
	return icloud, nil
}

// DriveService returns the DriveService instance, creating it on first call
func (c *Client) DriveService() (*DriveService, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.drive == nil {
		var err error
		c.drive, err = NewDriveService(c)
		if err != nil {
			return nil, err
		}
	}
	return c.drive, nil
}

// Request makes a request to the iCloud API, re-authenticating on 401/421
func (c *Client) Request(ctx context.Context, opts rest.Opts, request any, response any) (resp *http.Response, err error) {
	gen := c.sessionGen.Load()
	resp, err = c.Session.Request(ctx, opts, request, response)
	if err != nil && resp != nil && needsReauth(resp.StatusCode) {
		firstErr := err
		if err = c.Reauthenticate(ctx, resp.StatusCode, gen); err != nil {
			return nil, err
		}
		// The caller built opts for the old session: send the new
		// cookies, and the body again from its start.
		if _, ok := opts.ExtraHeaders["Cookie"]; ok {
			opts.ExtraHeaders = maps.Clone(opts.ExtraHeaders)
			opts.ExtraHeaders["Cookie"] = c.Session.GetCookieString()
		}
		if opts.Body != nil {
			seeker, ok := opts.Body.(io.Seeker)
			if !ok {
				return nil, fmt.Errorf("session expired and the request can't be repeated: %w", firstErr)
			}
			if _, err = seeker.Seek(0, io.SeekStart); err != nil {
				return nil, err
			}
		}
		return c.Session.Request(ctx, opts, request, response)
	}
	return resp, err
}

// needsReauth reports whether a response status asks for a new session
//
// 401/421 = session expired, 423 = missing PCS cookies (ADP)
func needsReauth(status int) bool {
	return status == 401 || status == 421 || status == 423
}

// SessionGen identifies the current session. Read it before a request
// and pass it to Reauthenticate if the request fails.
func (c *Client) SessionGen() uint64 {
	return c.sessionGen.Load()
}

// Reauthenticate renews the session after a request made with session
// generation gen failed with status.
//
// On 401/421 Apple has ended the session, so the saved cookies are
// dropped to sign in again with the trust token. It returns an error
// if that sign in needs 2FA.
func (c *Client) Reauthenticate(ctx context.Context, status int, gen uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Signing in again can't succeed until the user completes 2FA, and
	// each attempt may send a prompt to their devices.
	if c.Session.Requires2FA() {
		return errTrustTokenExpired
	}
	// Drop the session unless a concurrent request has renewed it already.
	if status != 423 && c.sessionGen.Load() == gen {
		fs.Debugf(nil, "iclouddrive: session expired (HTTP %d), signing in again", status)
		c.Session.mu.Lock()
		c.Session.Cookies = nil
		c.Session.mu.Unlock()
	}
	if err := c.authenticate(ctx); err != nil {
		return err
	}
	if c.Session.Requires2FA() {
		return errTrustTokenExpired
	}
	return nil
}

var errTrustTokenExpired = errors.New("trust token expired, please reauth")

// Authenticate authenticates the client, reusing existing session if valid
func (c *Client) Authenticate(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.authenticate(ctx)
}

// authenticate does the work of Authenticate. Call with c.mu held.
func (c *Client) authenticate(ctx context.Context) error {
	if err := c.authenticateSession(ctx); err != nil {
		return err
	}

	// Ensure PCS cookies after any successful auth path (ADP accounts)
	acquired, err := c.Session.ensurePCSCookies(ctx, c.pcsWSKey)
	if err != nil {
		return err
	}
	if acquired && c.sessionSaveCallback != nil {
		c.sessionSaveCallback(c.Session)
	}
	return nil
}

// authenticateSession establishes a valid session via the cheapest available path
func (c *Client) authenticateSession(ctx context.Context) error {
	// Skip /validate round-trip when saved session has cookies + service endpoints
	// Native client behavior: use cached session, reauth lazily on 401/421
	if len(c.Session.Cookies) > 0 && len(c.Session.AccountInfo.Webservices) > 0 {
		fs.Debugf(nil, "iclouddrive: reusing saved session")
		return nil
	}
	// Try loading cached service endpoints to avoid /validate round-trip (~5s)
	if len(c.Session.Cookies) > 0 && c.loadCachedWebservices() {
		fs.Debugf(nil, "iclouddrive: reusing session with cached endpoints")
		return nil
	}
	if len(c.Session.Cookies) > 0 {
		if err := c.Session.ValidateSession(ctx); err == nil {
			fs.Debugf(nil, "iclouddrive: valid session, no need to reauth")
			c.saveCachedWebservices()
			return nil
		}
		c.Session.Cookies = nil
	}

	fs.Debugf(nil, "iclouddrive: authenticating")
	for range 2 {
		if err := c.Session.SignIn(ctx, c.appleID, c.password); err != nil {
			return err
		}
		// The caller completes 2FA before accountLogin.
		if c.Session.Requires2FA() {
			return nil
		}
		err := c.Session.AuthWithToken(ctx)
		if err == nil {
			c.sessionGen.Add(1)
			c.saveCachedWebservices()
			if c.sessionSaveCallback != nil {
				c.sessionSaveCallback(c.Session)
			}
			return nil
		}
		if !errors.Is(err, ErrDomainChanged) {
			return err
		}
		c.Session.Cookies = nil
		c.Session.AccountInfo = AccountInfo{}
	}
	return errors.New("iCloud account domain changed repeatedly")
}

// loadCachedWebservices loads service endpoints from disk cache
func (c *Client) loadCachedWebservices() bool {
	data, err := os.ReadFile(filepath.Join(config.GetCacheDir(), cacheSubdir, c.remoteName, "webservices.json"))
	if err != nil {
		return false
	}
	var ws map[string]*webService
	if err := json.Unmarshal(data, &ws); err != nil {
		return false
	}
	if len(ws) == 0 {
		return false
	}
	c.Session.AccountInfo.Webservices = ws
	return true
}

// saveCachedWebservices persists service endpoints to disk
func (c *Client) saveCachedWebservices() {
	if len(c.Session.AccountInfo.Webservices) == 0 {
		return
	}
	saveJSONCache(filepath.Join(config.GetCacheDir(), cacheSubdir, c.remoteName), "webservices.json", c.Session.AccountInfo.Webservices)
}

// CacheDir returns the disk cache directory for this remote
func (c *Client) CacheDir() string {
	return filepath.Join(config.GetCacheDir(), cacheSubdir, c.remoteName)
}

// ClearCacheDir removes all disk cache files for a remote
func ClearCacheDir(remoteName string) {
	dir := filepath.Join(config.GetCacheDir(), cacheSubdir, filepath.Base(remoteName))
	if err := os.RemoveAll(dir); err != nil {
		fs.Debugf(nil, "iclouddrive: failed to clear cache: %v", err)
	}
}

// IntoReader marshals the provided values into a JSON encoded reader
func IntoReader(values any) (*bytes.Reader, error) {
	m, err := json.Marshal(values)
	if err != nil {
		return nil, err
	}
	return bytes.NewReader(m), nil
}

// RequestError holds info on a result state, icloud can return a 200 but the result is unknown
type RequestError struct {
	Status string
	Text   string
}

// Error satisfies the error interface
func (e *RequestError) Error() string {
	return fmt.Sprintf("%s: %s", e.Text, e.Status)
}

func newRequestError(status string, text string) *RequestError {
	return &RequestError{
		Status: strings.ToLower(status),
		Text:   text,
	}
}

// newRequestErrorf makes a new error from sprintf parameters
func newRequestErrorf(status string, text string, params ...any) *RequestError {
	return newRequestError(status, fmt.Sprintf(text, params...))
}
