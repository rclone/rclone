package pikpak

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/lib/oauthutil"
	"golang.org/x/oauth2"
)

// tokenSource holds the OAuth token for one Fs. It keeps the Fs's context for
// refreshes and never stores a caller's context.
type tokenSource struct {
	mu         sync.Mutex
	name       string
	m          configmap.Mapper
	conf       *oauthutil.Config
	baseCtx    context.Context // Fs lifetime
	baseClient *http.Client    // refresh client without tokenTransport
	tok        *oauth2.Token   // snapshot, replaced rather than mutated
	flight     *refreshFlight
	generation uint64
}

// refreshFlight is one in-progress token refresh shared by all waiters.
type refreshFlight struct {
	done chan struct{}
	tok  *oauth2.Token
	err  error
}

var errTokenRefreshSuperseded = errors.New("token refresh superseded by re-authorization")

// newTokenSource makes a token source for a long-lived Fs.
func newTokenSource(ctx context.Context, name string, m configmap.Mapper, conf *oauthutil.Config, baseClient *http.Client) (*tokenSource, error) {
	conf, _ = oauthutil.OverrideCredentials(name, m, conf)
	tok, err := oauthutil.GetToken(name, m)
	if err != nil {
		return nil, err
	}
	return &tokenSource{
		name:       name,
		m:          m,
		conf:       conf,
		baseCtx:    ctx,
		baseClient: baseClient,
		tok:        tok,
	}, nil
}

func copyToken(t *oauth2.Token) *oauth2.Token {
	c := *t
	return &c
}

// Token returns a valid access token, refreshing it if needed. waitCtx bounds
// how long this caller waits; it does not cancel the shared refresh.
func (ts *tokenSource) Token(waitCtx context.Context) (*oauth2.Token, error) {
	ts.mu.Lock()
	if ts.tok != nil && ts.tok.Valid() {
		tok := copyToken(ts.tok)
		ts.mu.Unlock()
		return tok, nil
	}

	// Pick up a token written by another process or by a re-login.
	fresh, getErr := oauthutil.GetToken(ts.name, ts.m)
	if getErr == nil && (ts.tok == nil || fresh.Valid() || fresh.RefreshToken != ts.tok.RefreshToken) {
		ts.tok = fresh
		if ts.flight != nil {
			ts.generation++
			ts.flight = nil
		}
		if fresh.Valid() {
			tok := copyToken(fresh)
			ts.mu.Unlock()
			return tok, nil
		}
	}

	if ts.tok == nil || ts.tok.RefreshToken == "" {
		noToken := ts.tok == nil
		ts.mu.Unlock()
		if noToken && getErr != nil {
			return nil, getErr
		}
		return nil, fserrors.FatalError(fmt.Errorf("token expired and there's no refresh token - manually refresh with \"rclone config reconnect %s:\"", ts.name))
	}

	if ts.flight == nil {
		ts.flight = &refreshFlight{done: make(chan struct{})}
		go ts.refresh(ts.flight, ts.tok, ts.generation)
	}
	flight := ts.flight
	ts.mu.Unlock()

	select {
	case <-flight.done:
		if flight.err != nil {
			return nil, flight.err
		}
		return copyToken(flight.tok), nil
	case <-waitCtx.Done():
		return nil, waitCtx.Err()
	}
}

func (ts *tokenSource) refresh(flight *refreshFlight, tok *oauth2.Token, generation uint64) {
	timeout := time.Duration(fs.GetConfig(ts.baseCtx).Timeout)
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ts.baseCtx, timeout)
	defer cancel()
	ctx = oauthutil.Context(ctx, ts.baseClient)

	newTok, err := ts.conf.MakeOauth2Config().TokenSource(ctx, tok).Token()

	ts.mu.Lock()
	if ts.generation != generation {
		ts.mu.Unlock()
		flight.err = errTokenRefreshSuperseded
		close(flight.done)
		return
	}
	if err == nil {
		ts.tok = newTok
		flight.tok = newTok
		if putErr := oauthutil.PutToken(ts.name, ts.m, newTok, false); putErr != nil {
			err = fmt.Errorf("couldn't store token: %w", putErr)
		}
	}
	if ts.flight == flight {
		ts.flight = nil
	}
	ts.mu.Unlock()
	flight.err = err
	close(flight.done)
}

// drop forgets the cached token so the next request re-reads the config.
// In-flight refreshes are discarded rather than allowed to overwrite it.
func (ts *tokenSource) drop() {
	ts.mu.Lock()
	ts.tok = nil
	ts.generation++
	ts.flight = nil
	ts.mu.Unlock()
}

type tokenTransport struct {
	base http.RoundTripper
	ts   *tokenSource
}

var _ http.RoundTripper = (*tokenTransport)(nil)

func (t *tokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tok, err := t.ts.Token(req.Context())
	if err != nil {
		return nil, err
	}
	req = req.Clone(req.Context())
	tok.SetAuthHeader(req)
	return t.base.RoundTrip(req)
}
