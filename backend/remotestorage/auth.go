package remotestorage

// Configuration: WebFinger discovery, then a browser login (OAuth implicit
// grant captured on a loopback listener) or, on a machine without a browser,
// "rclone authorize" elsewhere / a pasted token.
//
// rclone's lib/oauthutil only handles the authorization code flow, so this
// mirrors its conventions (config_is_local, config_refresh_token,
// config_token, "rclone authorize") instead of using it.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/rclone/rclone/backend/remotestorage/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/lib/oauthutil"
	"github.com/rclone/rclone/lib/rest"
)

const (
	relDraft = "http://tools.ietf.org/id/draft-dejong-remotestorage"
	// WebFinger link properties (draft-dejong-remotestorage §10)
	propVersion  = "http://remotestorage.io/spec/version"
	propImplicit = "http://tools.ietf.org/html/rfc6749#section-4.2"
	loginTimeout = 5 * time.Minute
)

// loginAddr is where the browser login listens: oauthutil's redirect address
// (tests listen on any free port instead)
var loginAddr = strings.TrimSuffix(strings.TrimPrefix(oauthutil.RedirectURL, "http://"), "/")

// openURL opens a URL in the user's browser (overridden in tests)
var openURL = func(u string) error { return oauthutil.OpenURL(u) }

// errWrongState is for a posted fragment which doesn't answer this login
var errWrongState = errors.New("authorization response has the wrong state")

// discovery is what WebFinger tells us about an account
type discovery struct {
	StorageRoot string
	AuthURL     string
	Version     string
}

// splitAddress splits user@host, where host may carry a port
func splitAddress(address string) (user, host string, err error) {
	at := strings.LastIndex(address, "@")
	if at < 1 || at == len(address)-1 {
		return "", "", fmt.Errorf("%q is not a remoteStorage address like alice@example.com", address)
	}
	return address[:at], address[at+1:], nil
}

// isLoopbackHost reports whether host (maybe with port) is this machine,
// where plain-http WebFinger is acceptable (local test servers)
func isLoopbackHost(host string) bool {
	h := host
	if hh, _, err := net.SplitHostPort(host); err == nil {
		h = hh
	}
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(h, "[]"))
	return ip != nil && ip.IsLoopback()
}

// discover looks up address (user@host) with WebFinger
func discover(ctx context.Context, address string) (*discovery, error) {
	_, host, err := splitAddress(address)
	if err != nil {
		return nil, err
	}
	schemes := []string{"https"}
	if isLoopbackHost(host) {
		schemes = append(schemes, "http")
	}
	srv := rest.NewClient(fshttp.NewClient(ctx))
	var lastErr error
	for _, scheme := range schemes {
		opts := rest.Opts{
			Method:       "GET",
			RootURL:      fmt.Sprintf("%s://%s/.well-known/webfinger", scheme, host),
			Parameters:   url.Values{"resource": {"acct:" + address}},
			ExtraHeaders: map[string]string{"Accept": "application/jrd+json, application/json"},
		}
		var wf api.WebFinger
		_, err := srv.CallJSON(ctx, &opts, nil, &wf)
		if err == nil {
			return parseLinks(wf.Links)
		}
		lastErr = fmt.Errorf("webfinger %s: %w", opts.RootURL, err)
	}
	return nil, lastErr
}

// parseLinks picks the remoteStorage link, accepting the legacy rels and
// properties real clients (remotestorage.js, rs-backup) tolerate
func parseLinks(links []api.Link) (*discovery, error) {
	for _, l := range links {
		if l.Rel != relDraft && !strings.EqualFold(l.Rel, "remotestorage") {
			continue
		}
		d := &discovery{StorageRoot: l.Href, Version: l.Type}
		if v, ok := l.Properties[propVersion].(string); ok && v != "" {
			d.Version = v
		}
		for _, k := range []string{propImplicit, "auth-endpoint"} {
			if v, ok := l.Properties[k].(string); ok && v != "" {
				d.AuthURL = v
				break
			}
		}
		if d.StorageRoot == "" || d.AuthURL == "" {
			continue
		}
		if err := checkSecureURL("storage root", d.StorageRoot); err != nil {
			return nil, err
		}
		if err := checkSecureURL("OAuth endpoint", d.AuthURL); err != nil {
			return nil, err
		}
		return d, nil
	}
	return nil, errors.New("webfinger: no remoteStorage link with a storage root and an OAuth endpoint")
}

// checkSecureURL checks that a URL found with WebFinger is https, or http on
// this machine (local test servers): the token goes to the storage root, the
// password to the OAuth endpoint, and that one is handed to the OS to open
func checkSecureURL(what, rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && (u.Scheme != "http" || !isLoopbackHost(u.Host))) {
		return fmt.Errorf("webfinger: %s %q must be an https URL", what, rawURL)
	}
	return nil
}

// loginPage runs in the browser at the redirect URI. The token arrives in
// the URL fragment, which never reaches a server, so post it back.
const loginPage = `<!doctype html><meta charset="utf-8"><title>rclone remoteStorage login</title>
<p id="m">Completing authorization…</p>
<script>
fetch("/fragment", {method: "POST", headers: {"Content-Type": "application/x-www-form-urlencoded"}, body: location.hash.slice(1)})
  .then(r => r.text()).then(t => document.getElementById("m").textContent = t)
  .catch(e => document.getElementById("m").textContent = "Failed: " + e);
</script>`

type grantResult struct {
	token string
	err   error
}

// loginRequest is a pending browser login
type loginRequest struct {
	authURL string // the URL the user must open
	result  chan grantResult
	srv     *http.Server
}

// startLogin starts a loopback listener and returns the authorization URL
// to open. client_id is the listener's origin and redirect_uri that origin
// plus "/" (same origin, no query: php-remote-storage and RSilo require it).
func startLogin(authURL, scope string) (*loginRequest, error) {
	// auth_url can be set by hand, and is handed to the OS to open
	if u, err := url.Parse(authURL); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("auth_url %q must be an http(s) URL", authURL)
	}
	// No fallback to another port: the origin is the client_id, so the
	// server would treat a login from another port as a different app
	ln, err := net.Listen("tcp", loginAddr)
	if err != nil {
		return nil, fmt.Errorf("failed to start login listener on %s (is another rclone login running?): %w", loginAddr, err)
	}
	origin := "http://" + ln.Addr().String()
	stateBytes := make([]byte, 16)
	if _, err := rand.Read(stateBytes); err != nil {
		_ = ln.Close()
		return nil, err
	}
	state := hex.EncodeToString(stateBytes)

	lr := &loginRequest{result: make(chan grantResult, 1)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, loginPage)
	})
	mux.HandleFunc("POST /fragment", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 16<<10))
		g := parseFragment(string(body), state)
		if g.err == errWrongState {
			// Any web page can post here, so this isn't the end of the login
			fs.Logf(nil, "Ignoring an authorization response with the wrong state")
			http.Error(w, g.err.Error(), http.StatusBadRequest)
			return
		}
		if g.err != nil {
			http.Error(w, g.err.Error(), http.StatusBadRequest)
		} else {
			_, _ = io.WriteString(w, "Authorized. You can close this window and return to rclone.")
		}
		select {
		case lr.result <- g:
		default:
		}
	})
	lr.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = lr.srv.Serve(ln) }()

	q := url.Values{
		"client_id":     {origin},
		"redirect_uri":  {origin + "/"},
		"response_type": {"token"},
		"scope":         {scope},
		"state":         {state},
	}
	sep := "?"
	if strings.Contains(authURL, "?") {
		sep = "&"
	}
	lr.authURL = authURL + sep + q.Encode()
	return lr, nil
}

// parseFragment checks the redirect fragment posted back by loginPage. One
// without this login's state is errWrongState whatever else it says.
func parseFragment(fragment, wantState string) grantResult {
	v, err := url.ParseQuery(fragment)
	switch {
	case err != nil || v.Get("state") != wantState:
		return grantResult{err: errWrongState}
	case v.Get("error") != "":
		return grantResult{err: fmt.Errorf("server refused authorization: %s %s", v.Get("error"), v.Get("error_description"))}
	case v.Get("access_token") == "":
		return grantResult{err: errors.New("authorization response has no access_token")}
	}
	return grantResult{token: v.Get("access_token")}
}

// wait for the browser to deliver the token, then stop the listener
func (lr *loginRequest) wait(ctx context.Context) (string, error) {
	defer func() { _ = lr.srv.Close() }()
	ctx, cancel := context.WithTimeout(ctx, loginTimeout)
	defer cancel()
	select {
	case g := <-lr.result:
		return g.token, g.err
	case <-ctx.Done():
		return "", fmt.Errorf("timed out waiting for the browser login: %w", ctx.Err())
	}
}

// login runs the whole browser flow and returns the token
func login(ctx context.Context, authURL, scope string, openBrowser bool) (string, error) {
	lr, err := startLogin(authURL, scope)
	if err != nil {
		return "", err
	}
	if openBrowser {
		fs.Logf(nil, "If your browser doesn't open automatically go to the following link: %s", lr.authURL)
		if err := openURL(lr.authURL); err != nil {
			fs.Logf(nil, "Failed to open browser automatically (%v) - please go to the link above", err)
		}
	} else {
		fs.Logf(nil, "Please go to the following link: %s", lr.authURL)
	}
	fs.Logf(nil, "Log in and authorize rclone for access")
	fs.Logf(nil, "Waiting for the browser...")
	return lr.wait(ctx)
}

// Config runs the configuration state machine
func Config(ctx context.Context, name string, m configmap.Mapper, in fs.ConfigIn) (*fs.ConfigOut, error) {
	authorizing, _ := m.Get(config.ConfigAuthorize) // running "rclone authorize"
	address, _ := m.Get("user_address")
	scope, _ := m.Get("scope")
	if scope == "" {
		scope = defaultScope
	}

	switch in.State {
	case "":
		token, _ := m.Get("token")
		switch {
		case authorizing != "":
			return fs.ConfigGoto("address")
		case token != "":
			// A remote configured by hand (no address) defaults to keeping the
			// token so a non-interactive "config create" doesn't ask for one
			return fs.ConfigConfirm("replace", address != "", "config_refresh_token", "Token already configured - replace it?")
		}
		return fs.ConfigGoto("address")

	case "replace":
		if in.Result == "false" {
			return nil, nil
		}
		return fs.ConfigGoto("address")

	case "address":
		if address == "" {
			if authorizing != "" {
				// "rclone authorize" takes every answer from its argument, so
				// there is nobody to ask
				return nil, errors.New("no remoteStorage address given: run \"rclone authorize\" with the text that \"rclone config\" shows on the machine being set up")
			}
			return fs.ConfigGoto("manual")
		}
		d, err := discover(ctx, address)
		if err != nil {
			return nil, fmt.Errorf("couldn't find remoteStorage for %q: %w", address, err)
		}
		fs.Logf(nil, "Found remoteStorage for %s: %s (%s)", address, d.StorageRoot, d.Version)
		m.Set("storage_root", d.StorageRoot)
		m.Set("auth_url", d.AuthURL)
		if authorizing != "" {
			return fs.ConfigGoto("login")
		}
		return fs.ConfigConfirm("islocal", true, "config_is_local", "Use web browser to automatically authenticate rclone with remote?\n * Say Y if the machine running rclone has a web browser you can use\n * Say N if running rclone on a (remote) machine without web browser access\nIf not sure try Y. If Y failed, try N.\n")

	case "islocal":
		if in.Result == "true" {
			return fs.ConfigGoto("login")
		}
		blob, err := configmap.Simple{"user_address": address, "scope": scope}.Encode()
		if err != nil {
			return nil, err
		}
		return fs.ConfigInputSensitive("authorize-result", "config_token", fmt.Sprintf(`For this to work, you will need rclone with the remotestorage backend on a
machine that has a web browser available. Execute the following there:

	rclone authorize "remotestorage" %q

Then paste the result. Alternatively paste a bearer token for %s.
`, blob, address))

	case "authorize-result":
		result := strings.TrimSpace(in.Result)
		outM := configmap.Simple{}
		if err := outM.Decode(result); err == nil && outM["token"] != "" {
			// "rclone authorize" output: what discovery and login set
			m.Set("storage_root", outM["storage_root"])
			m.Set("auth_url", outM["auth_url"])
			m.Set("token", outM["token"])
		} else {
			m.Set("token", result)
		}
		return nil, nil

	case "login":
		authURL, _ := m.Get("auth_url")
		noBrowser, _ := m.Get(config.ConfigAuthNoBrowser)
		token, err := login(ctx, authURL, scope, noBrowser == "")
		if err != nil {
			return nil, err
		}
		m.Set("token", token)
		return nil, nil

	case "manual":
		if root, _ := m.Get("storage_root"); root == "" {
			return fs.ConfigInput("manual-root", "storage_root", "Storage root URL, e.g. https://example.com/storage/alice")
		}
		if authURL, _ := m.Get("auth_url"); authURL != "" {
			// for servers WebFinger can't reach, e.g. plain http on a LAN
			return fs.ConfigGoto("login")
		}
		return fs.ConfigGoto("manual-token")

	case "manual-root":
		m.Set("storage_root", strings.TrimSpace(in.Result))
		return fs.ConfigGoto("manual-token")

	case "manual-token":
		return fs.ConfigInputSensitive("manual-token-result", "token", "OAuth bearer token")

	case "manual-token-result":
		m.Set("token", strings.TrimSpace(in.Result))
		return nil, nil
	}
	return nil, fmt.Errorf("unknown state %q", in.State)
}
