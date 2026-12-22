package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/lib/rest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeApple answers the sign in requests and one Drive endpoint, which
// accepts only the cookie that a successful sign in hands out.
type fakeApple struct {
	mu          sync.Mutex
	trusted     bool // whether sign in succeeds without 2FA
	signIns     int
	driveCalls  int
	driveBodies []string
}

const (
	deadCookie = "X-APPLE-WEBAUTH-TOKEN=dead"
	liveCookie = "X-APPLE-WEBAUTH-TOKEN=live"
	driveURL   = "https://p1-drivews.icloud.com/retrieveItemDetails"
)

func (f *fakeApple) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	status, body, header := http.StatusOK, "{}", http.Header{"Content-Type": {"application/json"}}
	switch req.URL.Path {
	case "/appleauth/auth/signin/init":
		b := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{2}, 256))
		body = `{"iteration":1,"salt":"c2FsdA==","protocol":"s2k","b":"` + b + `","c":"c"}`
	case "/appleauth/auth/signin/complete":
		f.signIns++
		if f.trusted {
			header.Set("X-Apple-Session-Token", "token")
		} else {
			status = http.StatusConflict
		}
	case "/setup/ws/1/accountLogin":
		header.Set("Set-Cookie", liveCookie)
		body = `{"webservices":{"drivews":{"url":"https://p1-drivews.icloud.com"}}}`
	case "/retrieveItemDetails":
		f.driveCalls++
		sent, _ := io.ReadAll(req.Body)
		f.driveBodies = append(f.driveBodies, string(sent))
		if req.Header.Get("Cookie") != liveCookie {
			status, body = http.StatusMisdirectedRequest, `{"reason":"Invalid global session","error":2}`
		}
	}
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

// newExpiredClient returns a client whose saved session Apple has ended,
// in the state NewFs leaves it in: cookies and endpoints both loaded.
func newExpiredClient(t *testing.T, apple *fakeApple) *Client {
	oldCacheDir := config.GetCacheDir()
	require.NoError(t, config.SetCacheDir(t.TempDir()))
	t.Cleanup(func() { _ = config.SetCacheDir(oldCacheDir) })

	c, err := New("user@example.com", "password", "trust", "client", []*http.Cookie{{Name: "X-APPLE-WEBAUTH-TOKEN", Value: "dead"}}, nil, "remote", "")
	require.NoError(t, err)
	c.Session.srv = rest.NewClient(&http.Client{Transport: apple})
	c.Session.AccountInfo.Webservices = map[string]*webService{WsDrive: {URL: "https://p1-drivews.icloud.com"}}
	return c
}

func driveRequest(c *Client) (*http.Response, error) {
	opts := rest.Opts{
		Method:       "POST",
		RootURL:      driveURL,
		ExtraHeaders: c.Session.GetHeaders(nil),
		Body:         strings.NewReader("body"),
	}
	return c.Request(context.Background(), opts, nil, nil)
}

func TestRequestSignsInAgainWhenTheSessionExpired(t *testing.T) {
	apple := &fakeApple{trusted: true}
	c := newExpiredClient(t, apple)
	saved := 0
	c.sessionSaveCallback = func(*Session) { saved++ }

	resp, err := driveRequest(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, 1, apple.signIns)
	assert.Equal(t, 1, saved, "the new cookies are saved")
	assert.Equal(t, liveCookie, c.Session.GetCookieString())
	assert.Equal(t, []string{"body", "body"}, apple.driveBodies, "the repeat sends the body again")

	// The renewed session is used without signing in again.
	_, err = driveRequest(c)
	require.NoError(t, err)
	assert.Equal(t, 1, apple.signIns)
}

func TestRequestSignsInOnceWhenTheTrustTokenExpired(t *testing.T) {
	apple := &fakeApple{}
	c := newExpiredClient(t, apple)

	for range 3 {
		_, err := driveRequest(c)
		require.ErrorIs(t, err, errTrustTokenExpired)
	}
	assert.Equal(t, 1, apple.signIns, "a sign in that needs 2FA isn't repeated")
}

func TestConcurrentRequestsRenewTheSessionOnce(t *testing.T) {
	apple := &fakeApple{trusted: true}
	c := newExpiredClient(t, apple)

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, err := driveRequest(c)
			assert.NoError(t, err)
		})
	}
	wg.Wait()
	assert.Equal(t, 1, apple.signIns)
}

func TestReauthenticateKeepsTheSessionForMissingPCSCookies(t *testing.T) {
	apple := &fakeApple{trusted: true}
	c := newExpiredClient(t, apple)

	require.NoError(t, c.Reauthenticate(context.Background(), http.StatusLocked, c.SessionGen()))
	assert.Equal(t, 0, apple.signIns)
	assert.Equal(t, deadCookie, c.Session.GetCookieString())
}
