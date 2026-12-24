//go:build (linux && (386 || amd64 || arm || arm64 || loong64 || ppc64le || riscv64 || s390x)) || (windows && (386 || amd64 || arm64)) || (darwin && (amd64 || arm64)) || (freebsd && (386 || amd64 || arm || arm64)) || ((netbsd || openbsd) && amd64)

package sdk

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ProtonMail/go-srp"
	"github.com/coreos/go-semver/semver"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/lib/pacer"
)

const (
	apiURL = "https://drive-api.proton.me"

	codeOK              = 1000
	codeAddressNotFound = 33102

	passwordModeTwo = 2
	twoFactorTOTP   = 1

	saltedKeyPassLength = 31
	srpBits             = 2048

	minSleep = 100 * time.Millisecond
	maxSleep = 30 * time.Second
)

// Errors returned when more information is needed to log in
var (
	ErrNoPassword        = errors.New("username and password are required")
	ErrNoMailboxPassword = errors.New("this account needs a mailbox password")
	ErrNo2FA             = errors.New("this account needs a 2FA code or OTP secret key")
)

// APIError is an error response of the Proton API to a request made by Go.
type APIError struct {
	Status  int
	Code    int
	Message string `json:"Error"`
}

// Error satisfies the error interface
func (e *APIError) Error() string {
	return fmt.Sprintf("%s (Code=%d, Status=%d)", e.Message, e.Code, e.Status)
}

// Credentials are what is needed to continue a session.
type Credentials struct {
	UID           string
	AccessToken   string
	RefreshToken  string
	SaltedKeyPass string // base64
}

func (c Credentials) complete() bool {
	return c.UID != "" && c.AccessToken != "" && c.RefreshToken != "" && c.SaltedKeyPass != ""
}

// session makes authenticated requests.
type session struct {
	opt    *Options
	client *http.Client
	pacer  *fs.Pacer
	// onServerTime is called with the time in responses
	onServerTime func(time.Time)
	noticeOnce   sync.Once

	renewMu  sync.Mutex // held while renewing the credentials
	loginErr error      // why it is no use to log in again

	mu    sync.Mutex // protects creds
	creds Credentials
}

func newSession(ctx context.Context, opt *Options) *session {
	return &session{
		opt:    opt,
		client: &http.Client{Transport: opt.Transport},
		pacer:  fs.NewPacer(ctx, pacer.NewDefault(pacer.MinSleep(minSleep), pacer.MaxSleep(maxSleep))),
		creds:  opt.LoadCredentials(),
	}
}

func (s *session) credentials() Credentials {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.creds
}

func (s *session) setCredentials(creds Credentials) {
	s.mu.Lock()
	s.creds = creds
	s.mu.Unlock()
	s.opt.SaveCredentials(creds)
}

type request struct {
	method      string
	url         string
	header      map[string]string
	contentType string
	body        []byte
}

type response struct {
	status     int
	statusText string
	header     http.Header
	body       []byte
}

// send makes one attempt at req
func (s *session) send(ctx context.Context, req *request) (*response, error) {
	httpReq, err := http.NewRequestWithContext(ctx, req.method, req.url, bytes.NewReader(req.body))
	if err != nil {
		return nil, err
	}
	for name, value := range req.header {
		httpReq.Header.Set(name, value)
	}
	if req.contentType != "" {
		httpReq.Header.Set("Content-Type", req.contentType)
	}
	httpReq.Header.Set("x-pm-appversion", s.opt.AppVersion)
	// The storage servers get a token for each block instead
	if creds := s.credentials(); creds.UID != "" && strings.HasPrefix(req.url, apiURL+"/") {
		httpReq.Header.Set("x-pm-uid", creds.UID)
		httpReq.Header.Set("Authorization", "Bearer "+creds.AccessToken)
	}
	httpRes, err := s.client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer func() { _ = httpRes.Body.Close() }()
	body, err := readBody(httpRes)
	if err != nil {
		return nil, err
	}
	if t, err := http.ParseTime(httpRes.Header.Get("Date")); err == nil && s.onServerTime != nil {
		s.onServerTime(t)
	}
	return &response{
		status:     httpRes.StatusCode,
		statusText: strings.TrimPrefix(httpRes.Status, strconv.Itoa(httpRes.StatusCode)+" "),
		header:     httpRes.Header,
		body:       body,
	}, nil
}

func readBody(res *http.Response) ([]byte, error) {
	var buf bytes.Buffer
	if res.ContentLength > 0 && res.ContentLength < 16<<20 {
		buf.Grow(int(res.ContentLength) + bytes.MinRead)
	}
	_, err := buf.ReadFrom(res.Body)
	return buf.Bytes(), err
}

// do makes a request, renewing the credentials if they have expired
func (s *session) do(ctx context.Context, req *request) (*response, error) {
	token := s.credentials().AccessToken
	res, err := s.send(ctx, req)
	if err != nil || res.status != http.StatusUnauthorized || !strings.HasPrefix(req.url, apiURL+"/") {
		return res, err
	}
	if err := s.renew(ctx, token); err != nil {
		return nil, fmt.Errorf("failed to renew session: %w", err)
	}
	return s.send(ctx, req)
}

// api calls the API with in as JSON unless it is nil, and decodes the
// response into out unless that is nil.
func (s *session) api(ctx context.Context, do func(context.Context, *request) (*response, error), method, path string, in, out any) error {
	req := &request{method: method, url: apiURL + path, header: map[string]string{"Accept": "application/vnd.protonmail.v1+json"}}
	if in != nil {
		var err error
		if req.body, err = json.Marshal(in); err != nil {
			return err
		}
		req.contentType = "application/json"
	}
	return s.pacer.Call(func() (bool, error) {
		res, err := do(ctx, req)
		if err != nil {
			return ctx.Err() == nil && fserrors.ShouldRetry(err), err
		}
		apiErr := &APIError{Status: res.status}
		if err := json.Unmarshal(res.body, apiErr); err != nil || res.status >= 400 || apiErr.Code != codeOK {
			if apiErr.Message == "" {
				apiErr.Message = res.statusText
			}
			if res.status == http.StatusTooManyRequests {
				if seconds, err := strconv.Atoi(res.header.Get("Retry-After")); err == nil {
					return true, pacer.RetryAfterError(apiErr, time.Duration(seconds)*time.Second)
				}
				return true, apiErr
			}
			return res.status >= 500, apiErr
		}
		if out == nil {
			return false, nil
		}
		return false, json.Unmarshal(res.body, out)
	})
}

// renew replaces the credentials after the server rejected accessToken
func (s *session) renew(ctx context.Context, accessToken string) error {
	s.renewMu.Lock()
	defer s.renewMu.Unlock()
	creds := s.credentials()
	if creds.AccessToken != accessToken {
		return nil // renewed while waiting for the lock
	}
	err := s.refresh(ctx, creds)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status == http.StatusTooManyRequests || apiErr.Status >= 500 {
		return err
	}
	// A refresh token works once, so another rclone may have used it
	if saved := s.opt.LoadCredentials(); saved.complete() && saved.RefreshToken != creds.RefreshToken {
		fs.Debugf(nil, "Using the Proton session renewed by another process")
		s.mu.Lock()
		s.creds = saved
		s.mu.Unlock()
		return nil
	}
	fs.Debugf(nil, "Proton session can't be refreshed, logging in again: %v", err)
	return s.login(ctx)
}

func (s *session) refresh(ctx context.Context, creds Credentials) error {
	var auth struct {
		UID          string
		AccessToken  string
		RefreshToken string
	}
	err := s.api(ctx, s.send, "POST", "/auth/v4/refresh", map[string]string{
		"ResponseType": "token",
		"GrantType":    "refresh_token",
		"RefreshToken": creds.RefreshToken,
	}, &auth)
	if err != nil {
		return err
	}
	if auth.UID != "" {
		creds.UID = auth.UID
	}
	if auth.RefreshToken != "" {
		creds.RefreshToken = auth.RefreshToken
	}
	creds.AccessToken = auth.AccessToken
	s.setCredentials(creds)
	return nil
}

// login starts a new session with the password. After it failed it returns
// the same error, as repeated attempts can get the account locked.
func (s *session) login(ctx context.Context) error {
	if s.loginErr != nil {
		return s.loginErr
	}
	err := s.tryLogin(ctx)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status != http.StatusTooManyRequests && apiErr.Status < 500 {
		s.loginErr = err
	}
	return err
}

func (s *session) tryLogin(ctx context.Context) error {
	opt := s.opt
	if opt.Username == "" || opt.Password == "" {
		return ErrNoPassword
	}
	s.mu.Lock()
	s.creds = Credentials{}
	s.mu.Unlock()

	var info struct {
		Version         int
		Modulus         string
		ServerEphemeral string
		Salt            string
		SRPSession      string
	}
	err := s.api(ctx, s.send, "POST", "/core/v4/auth/info", map[string]string{
		"Intent":   "Proton",
		"Username": opt.Username,
	}, &info)
	if err != nil {
		return err
	}
	srpAuth, err := srp.NewAuth(info.Version, opt.Username, []byte(opt.Password), info.Salt, info.Modulus, info.ServerEphemeral)
	if err != nil {
		return err
	}
	proofs, err := srpAuth.GenerateProofs(srpBits)
	if err != nil {
		return err
	}
	var auth struct {
		UID          string
		AccessToken  string
		RefreshToken string
		ServerProof  string
		PasswordMode int
		TwoFactor    struct{ Enabled int } `json:"2FA"`
	}
	err = s.api(ctx, s.send, "POST", "/core/v4/auth", map[string]any{
		"Username":        opt.Username,
		"SRPSession":      info.SRPSession,
		"ClientProof":     base64.StdEncoding.EncodeToString(proofs.ClientProof),
		"ClientEphemeral": base64.StdEncoding.EncodeToString(proofs.ClientEphemeral),
	}, &auth)
	if err != nil {
		return err
	}
	if auth.ServerProof != base64.StdEncoding.EncodeToString(proofs.ExpectedServerProof) {
		return errors.New("server failed to prove that it knows the password")
	}
	creds := Credentials{UID: auth.UID, AccessToken: auth.AccessToken, RefreshToken: auth.RefreshToken}
	s.mu.Lock()
	s.creds = creds
	s.mu.Unlock()

	if auth.TwoFactor.Enabled != 0 {
		if auth.TwoFactor.Enabled&twoFactorTOTP == 0 {
			return errors.New("this account only has security keys for 2FA, which aren't supported")
		}
		code, err := opt.TwoFactorCode()
		if err != nil {
			return err
		}
		if code == "" {
			return ErrNo2FA
		}
		err = s.api(ctx, s.send, "POST", "/core/v4/auth/2fa", map[string]string{"TwoFactorCode": code}, nil)
		if err != nil {
			return fmt.Errorf("2FA failed: %w", err)
		}
	}

	keyPassword := opt.Password
	if auth.PasswordMode == passwordModeTwo {
		if opt.MailboxPassword == "" {
			return ErrNoMailboxPassword
		}
		keyPassword = opt.MailboxPassword
	}
	saltedKeyPass, err := s.saltKeyPassword(ctx, keyPassword)
	if err != nil {
		return err
	}
	creds.SaltedKeyPass = base64.StdEncoding.EncodeToString(saltedKeyPass)
	s.setCredentials(creds)
	return nil
}

// saltKeyPassword returns the password which unlocks the keys of the user
func (s *session) saltKeyPassword(ctx context.Context, password string) ([]byte, error) {
	user, err := s.user(ctx, s.send)
	if err != nil {
		return nil, err
	}
	if len(user.Keys) == 0 {
		return nil, errors.New("account has no keys, log in with a browser first")
	}
	var salts struct {
		KeySalts []struct{ ID, KeySalt string }
	}
	if err := s.api(ctx, s.send, "GET", "/core/v4/keys/salts", nil, &salts); err != nil {
		return nil, err
	}
	for _, salt := range salts.KeySalts {
		if salt.ID != user.Keys[0].ID {
			continue
		}
		b, err := base64.StdEncoding.DecodeString(salt.KeySalt)
		if err != nil {
			return nil, err
		}
		hashed, err := srp.MailboxPassword([]byte(password), b)
		if err != nil {
			return nil, err
		}
		return hashed[len(hashed)-saltedKeyPassLength:], nil
	}
	return nil, errors.New("no salt found for the user key")
}

// logout ends the session
func (s *session) logout(ctx context.Context) error {
	err := s.api(ctx, s.do, "DELETE", "/auth/v4", nil, nil)
	s.setCredentials(Credentials{})
	return err
}

type user struct {
	MaxSpace  int64
	UsedSpace int64
	Keys      []accountKey
}

func (s *session) user(ctx context.Context, do func(context.Context, *request) (*response, error)) (*user, error) {
	var res struct{ User user }
	err := s.api(ctx, do, "GET", "/core/v4/users", nil, &res)
	return &res.User, err
}

func (s *session) addresses(ctx context.Context) ([]address, error) {
	var res struct{ Addresses []address }
	err := s.api(ctx, s.do, "GET", "/core/v4/addresses", nil, &res)
	return res.Addresses, err
}

// publicKeys returns the armored keys of email, or none if it isn't an
// address of a Proton user.
func (s *session) publicKeys(ctx context.Context, email string) ([]string, error) {
	var res struct {
		Address struct {
			Keys []struct{ PublicKey string }
		}
	}
	query := url.Values{"Email": {email}, "InternalOnly": {"1"}}
	err := s.api(ctx, s.do, "GET", "/core/v4/keys/all?"+query.Encode(), nil, &res)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Code == codeAddressNotFound {
		return nil, nil
	}
	keys := make([]string, len(res.Address.Keys))
	for i, key := range res.Address.Keys {
		keys[i] = key.PublicKey
	}
	return keys, err
}

// networkError makes the SDK retry the request
type networkError struct{ error }

func (networkError) jsName() string  { return "NetworkError" }
func (e networkError) Unwrap() error { return e.error }

// fetchOp makes a request for the SDK
func (s *session) fetchOp(ctx context.Context, args []byte, in buffers, out *buffers) (any, error) {
	var fetch struct {
		URL       string
		Method    string
		Headers   map[string]string
		TimeoutMs int64
		Body      *ref
		Form      []struct {
			Name     string
			FileName string
			Type     string
			Data     *ref
		}
	}
	if err := json.Unmarshal(args, &fetch); err != nil {
		return nil, err
	}
	req := &request{method: fetch.Method, url: fetch.URL, header: fetch.Headers, body: in.get(fetch.Body)}
	if fetch.Form != nil {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		for _, field := range fetch.Form {
			disposition := map[string]string{"name": field.Name}
			if field.FileName != "" {
				disposition["filename"] = field.FileName
			}
			header := textproto.MIMEHeader{}
			header.Set("Content-Disposition", mime.FormatMediaType("form-data", disposition))
			if field.FileName != "" {
				header.Set("Content-Type", "application/octet-stream")
			}
			if field.Type != "" {
				header.Set("Content-Type", field.Type)
			}
			part, err := form.CreatePart(header)
			if err != nil {
				return nil, err
			}
			if _, err := part.Write(in.get(field.Data)); err != nil {
				return nil, err
			}
		}
		if err := form.Close(); err != nil {
			return nil, err
		}
		req.body = body.Bytes()
		req.contentType = form.FormDataContentType()
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(fetch.TimeoutMs)*time.Millisecond)
	defer cancel()
	res, err := s.do(ctx, req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var urlErr *url.Error
		if errors.As(err, &urlErr) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, networkError{err}
		}
		return nil, err
	}
	s.checkRequirements(res.header)
	headers := make(map[string]string, len(res.header))
	for name := range res.header {
		headers[name] = res.header.Get(name)
	}
	return map[string]any{
		"status":     res.status,
		"statusText": res.statusText,
		"headers":    headers,
		"data":       out.add(res.body),
	}, nil
}

// checkRequirements tells the user once if the server wants a newer SDK
func (s *session) checkRequirements(header http.Header) {
	current, err := semver.NewVersion(Version)
	if err != nil {
		return
	}
	for field := range strings.FieldsSeq(header.Get("x-pm-drive-platform-requirements")) {
		value, ok := strings.CutPrefix(field, "required=")
		if !ok {
			continue
		}
		if required, err := semver.NewVersion(value); err == nil && current.LessThan(*required) {
			s.noticeOnce.Do(func() {
				fs.Logf(nil, "Proton Drive requires version %s of its SDK but rclone has %s - please update rclone", required, current)
			})
		}
	}
}
