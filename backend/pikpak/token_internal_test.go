package pikpak

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/lib/oauthutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

func testToken(access, refresh string, valid time.Duration) *oauth2.Token {
	return &oauth2.Token{
		AccessToken:  access,
		TokenType:    "Bearer",
		RefreshToken: refresh,
		Expiry:       time.Now().Add(valid),
	}
}

func newTokenSourceWithToken(baseCtx context.Context, t *testing.T, m configmap.Mapper, url string, client *http.Client) *tokenSource {
	t.Helper()
	ts, err := newTokenSource(baseCtx, "pikpak", m, &oauthutil.Config{
		ClientID:  "client",
		TokenURL:  url,
		AuthStyle: oauth2.AuthStyleInParams,
	}, client)
	require.NoError(t, err)
	return ts
}

// TestTokenSourceRefreshSurvivesCanceledWaiter pins the lifetime split: a
// request that gives up waiting must not cancel the shared token refresh.
func TestTokenSourceRefreshSurvivesCanceledWaiter(t *testing.T) {
	var startedOnce sync.Once
	started := make(chan struct{})
	release := make(chan struct{})
	var refreshes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshes.Add(1)
		startedOnce.Do(func() { close(started) })
		<-release
		if err := r.Context().Err(); err != nil {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"new","token_type":"Bearer","refresh_token":"refresh-new","expires_in":3600}`)
	}))
	t.Cleanup(srv.Close)
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	m := configmap.Simple{}
	require.NoError(t, oauthutil.PutToken("pikpak", m, testToken("old", "refresh-old", -time.Hour), false))
	ts := newTokenSourceWithToken(context.Background(), t, m, srv.URL+"/token", srv.Client())

	waitCtx, cancel := context.WithCancel(context.Background())
	waiterDone := make(chan error, 1)
	go func() {
		_, err := ts.Token(waitCtx)
		waiterDone <- err
	}()
	<-started
	cancel()
	require.ErrorIs(t, <-waiterDone, context.Canceled)

	releaseOnce.Do(func() { close(release) })
	tok, err := ts.Token(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "new", tok.AccessToken)
	assert.Equal(t, int32(1), refreshes.Load(), "shared refresh must run once")
}

// TestDropPicksUpNewLoginWithoutRefresh checks that after a re-login writes the
// config, drop lets the next request see it without refreshing the revoked one.
func TestDropPicksUpNewLoginWithoutRefresh(t *testing.T) {
	var refreshes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshes.Add(1)
		http.Error(w, "refresh must not be called", http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)

	m := configmap.Simple{}
	require.NoError(t, oauthutil.PutToken("pikpak", m, testToken("A", "refresh-A", time.Hour), false))
	ts := newTokenSourceWithToken(context.Background(), t, m, srv.URL+"/token", srv.Client())

	tok, err := ts.Token(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "A", tok.AccessToken)

	require.NoError(t, oauthutil.PutToken("pikpak", m, testToken("B", "refresh-B", time.Hour), false))
	ts.drop()
	tok, err = ts.Token(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "B", tok.AccessToken)
	assert.Equal(t, int32(0), refreshes.Load())
}

// TestDropDiscardsInFlightRefresh checks an old refresh cannot overwrite a new
// login token written while the refresh is in flight.
func TestDropDiscardsInFlightRefresh(t *testing.T) {
	var startedOnce sync.Once
	started := make(chan struct{})
	release := make(chan struct{})
	var refreshes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshes.Add(1)
		startedOnce.Do(func() { close(started) })
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"stale","token_type":"Bearer","refresh_token":"refresh-stale","expires_in":3600}`)
	}))
	t.Cleanup(srv.Close)
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	m := configmap.Simple{}
	require.NoError(t, oauthutil.PutToken("pikpak", m, testToken("old", "refresh-old", -time.Hour), false))
	ts := newTokenSourceWithToken(context.Background(), t, m, srv.URL+"/token", srv.Client())

	oldDone := make(chan error, 1)
	go func() {
		_, err := ts.Token(context.Background())
		oldDone <- err
	}()
	<-started

	require.NoError(t, oauthutil.PutToken("pikpak", m, testToken("new", "refresh-new", time.Hour), false))
	ts.drop()
	tok, err := ts.Token(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "new", tok.AccessToken)

	releaseOnce.Do(func() { close(release) })
	require.ErrorIs(t, <-oldDone, errTokenRefreshSuperseded)
	tok, err = ts.Token(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "new", tok.AccessToken)
	assert.Equal(t, int32(1), refreshes.Load())
	configToken, err := oauthutil.GetToken("pikpak", m)
	require.NoError(t, err)
	assert.Equal(t, "new", configToken.AccessToken, "stale refresh must not overwrite config")
}

// TestTokenTransportHeaders checks the header is set on a cloned request and
// the caller's request is left untouched.
func TestTokenTransportHeaders(t *testing.T) {
	m := configmap.Simple{}
	require.NoError(t, oauthutil.PutToken("pikpak", m, testToken("A", "refresh-A", time.Hour), false))
	ts := newTokenSourceWithToken(context.Background(), t, m, "http://example.invalid/token", &http.Client{})

	var gotAuth string
	tr := &tokenTransport{
		base: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			gotAuth = r.Header.Get("Authorization")
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(nil), Request: r}, nil
		}),
		ts: ts,
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.invalid/", nil)
	require.NoError(t, err)
	_, err = tr.RoundTrip(req)
	require.NoError(t, err)
	assert.Equal(t, "Bearer A", gotAuth)
	assert.Empty(t, req.Header.Get("Authorization"))
}

// TestFsUsesTokenTransport checks the Fs client sends the token written by a
// re-login, then refreshes it through the mount context after drop.
func TestFsUsesTokenTransport(t *testing.T) {
	var refreshes atomic.Int32
	var lastAuth atomic.Value
	lastAuth.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			refreshes.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"refreshed","token_type":"Bearer","refresh_token":"refresh-refreshed","expires_in":3600}`)
			return
		}
		lastAuth.Store(r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	m := configmap.Simple{"token_url": srv.URL + "/token"}
	require.NoError(t, oauthutil.PutToken("pikpak", m, testToken("A", "refresh-A", time.Hour), false))
	ctx, _ := fs.AddConfig(context.Background())
	f := &Fs{name: "pikpak", m: m, tokenMu: new(sync.Mutex)}
	require.NoError(t, f.newClientWithPacer(ctx))
	get := func() {
		resp, err := f.client.Get(srv.URL)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
	}

	get()
	assert.Equal(t, "Bearer A", lastAuth.Load())

	require.NoError(t, oauthutil.PutToken("pikpak", m, testToken("B", "refresh-B", time.Hour), false))
	f.ts.drop()
	get()
	assert.Equal(t, "Bearer B", lastAuth.Load())
	assert.Equal(t, int32(0), refreshes.Load(), "re-login must not refresh the old token")

	require.NoError(t, oauthutil.PutToken("pikpak", m, testToken("B", "refresh-B", -time.Hour), false))
	f.ts.drop()
	get()
	assert.Equal(t, "Bearer refreshed", lastAuth.Load())
	assert.Equal(t, int32(1), refreshes.Load())
}

// TestTokenTransportConcurrentDrop runs header reads alongside drop to keep
// the race detector honest about the snapshot swap.
func TestTokenTransportConcurrentDrop(t *testing.T) {
	m := configmap.Simple{}
	require.NoError(t, oauthutil.PutToken("pikpak", m, testToken("A", "refresh-A", time.Hour), false))
	ts := newTokenSourceWithToken(context.Background(), t, m, "http://example.invalid/token", &http.Client{})
	tr := &tokenTransport{
		base: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(nil), Request: r}, nil
		}),
		ts: ts,
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.invalid/", nil)
			_, _ = tr.RoundTrip(req)
		}()
		go func() {
			defer wg.Done()
			ts.drop()
		}()
	}
	wg.Wait()
}
