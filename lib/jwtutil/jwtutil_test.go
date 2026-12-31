package jwtutil

import (
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type trackingBody struct {
	io.Reader
	closed   atomic.Bool
	closeErr error
}

func (b *trackingBody) Close() error {
	b.closed.Store(true)
	return b.closeErr
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestConfigClosesResponseBody(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	t.Run("non-200 closes body", func(t *testing.T) {
		body := &trackingBody{Reader: strings.NewReader("unauthorized")}
		client := &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Status:     "401 Unauthorized",
					Body:       body,
					Header:     make(http.Header),
				}, nil
			}),
		}

		err := Config("id", "name", "https://example.invalid/token", jwt.MapClaims{}, nil, nil, key, configmap.Simple{}, client)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "401 Unauthorized")
		assert.True(t, body.closed.Load(), "response body must be closed on non-200 status")
	})

	t.Run("non-200 preserves status error when close fails", func(t *testing.T) {
		body := &trackingBody{
			Reader:   strings.NewReader("error"),
			closeErr: errors.New("close failed"),
		}
		client := &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Status:     "500 Internal Server Error",
					Body:       body,
					Header:     make(http.Header),
				}, nil
			}),
		}

		err := Config("id", "name", "https://example.invalid/token", jwt.MapClaims{}, nil, nil, key, configmap.Simple{}, client)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "500 Internal Server Error")
		assert.True(t, body.closed.Load(), "response body must be closed on non-200 status")
	})

	t.Run("200 propagates close error", func(t *testing.T) {
		closeErr := errors.New("close failed")
		body := &trackingBody{
			Reader:   strings.NewReader(`{"access_token":"tok","token_type":"Bearer","expires_in":3600}`),
			closeErr: closeErr,
		}
		client := &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Body:       body,
					Header:     make(http.Header),
				}, nil
			}),
		}

		err := Config("id", "name", "https://example.invalid/token", jwt.MapClaims{}, nil, nil, key, configmap.Simple{}, client)
		require.Error(t, err)
		assert.ErrorIs(t, err, closeErr)
		assert.True(t, body.closed.Load(), "response body must be closed on 200 status")
	})
}
