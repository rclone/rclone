package http

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMiddlewareAuth(t *testing.T) {
	servers := []struct {
		name         string
		expectedUser string
		remoteUser   string
		http         Config
		auth         AuthConfig
		user         string
		pass         string
	}{
		{
			name: "Basic",
			http: Config{
				ListenAddr: []string{"127.0.0.1:0"},
			},
			auth: AuthConfig{
				Realm:     "test",
				BasicUser: "test",
				BasicPass: "test",
			},
			user: "test",
			pass: "test",
		},
		{
			name: "Htpasswd/MD5",
			http: Config{
				ListenAddr: []string{"127.0.0.1:0"},
			},
			auth: AuthConfig{
				Realm:    "test",
				HtPasswd: "./testdata/.htpasswd",
			},
			user: "md5",
			pass: "md5",
		},
		{
			name: "Htpasswd/SHA",
			http: Config{
				ListenAddr: []string{"127.0.0.1:0"},
			},
			auth: AuthConfig{
				Realm:    "test",
				HtPasswd: "./testdata/.htpasswd",
			},
			user: "sha",
			pass: "sha",
		},
		{
			name: "Htpasswd/Bcrypt",
			http: Config{
				ListenAddr: []string{"127.0.0.1:0"},
			},
			auth: AuthConfig{
				Realm:    "test",
				HtPasswd: "./testdata/.htpasswd",
			},
			user: "bcrypt",
			pass: "bcrypt",
		},
		{
			name: "Custom",
			http: Config{
				ListenAddr: []string{"127.0.0.1:0"},
			},
			auth: AuthConfig{
				Realm: "test",
				CustomAuthFn: func(r *http.Request, user, pass string) (value any, err error) {
					if user == "custom" && pass == "custom" && r.RemoteAddr != "" {
						return true, nil
					}
					return nil, errors.New("invalid credentials")
				},
			},
			user: "custom",
			pass: "custom",
		}, {
			name:         "UserFromHeader",
			remoteUser:   "remoteUser",
			expectedUser: "remoteUser",
			http: Config{
				ListenAddr: []string{"127.0.0.1:0"},
			},
			auth: AuthConfig{
				UserFromHeader: "X-Remote-User",
			},
		}, {
			name:         "UserFromHeader/MixedWithHtPasswd",
			remoteUser:   "remoteUser",
			expectedUser: "md5",
			http: Config{
				ListenAddr: []string{"127.0.0.1:0"},
			},
			auth: AuthConfig{
				UserFromHeader: "X-Remote-User",
				Realm:          "test",
				HtPasswd:       "./testdata/.htpasswd",
			},
			user: "md5",
			pass: "md5",
		},
	}
	for _, ss := range servers {
		t.Run(ss.name, func(t *testing.T) {
			s, err := NewServer(context.Background(), WithConfig(ss.http), WithAuth(ss.auth))
			require.NoError(t, err)
			defer func() {
				require.NoError(t, s.Shutdown())
			}()

			expected := []byte("secret-page")
			if ss.expectedUser != "" {
				s.Router().Mount("/", testAuthUserHandler())
			} else {
				s.Router().Mount("/", testEchoHandler(expected))
			}

			s.Serve()

			url := testGetServerURL(t, s)

			t.Run("NoCreds", func(t *testing.T) {
				client := &http.Client{}
				req, err := http.NewRequest("GET", url, nil)
				require.NoError(t, err)

				resp, err := client.Do(req)
				require.NoError(t, err)
				defer func() {
					_ = resp.Body.Close()
				}()

				require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "using no creds should return unauthorized")
				if ss.auth.UserFromHeader == "" {
					wwwAuthHeader := resp.Header.Get("WWW-Authenticate")
					require.NotEmpty(t, wwwAuthHeader, "resp should contain WWW-Authtentication header")
					require.Contains(t, wwwAuthHeader, fmt.Sprintf("realm=%q", ss.auth.Realm), "WWW-Authtentication header should contain relam")
				}
			})
			t.Run("BadCreds", func(t *testing.T) {
				client := &http.Client{}
				req, err := http.NewRequest("GET", url, nil)
				require.NoError(t, err)

				if ss.user != "" {
					req.SetBasicAuth(ss.user+"BAD", ss.pass+"BAD")
				}

				if ss.auth.UserFromHeader != "" {
					req.Header.Set(ss.auth.UserFromHeader, "/test:")
				}

				resp, err := client.Do(req)
				require.NoError(t, err)
				defer func() {
					_ = resp.Body.Close()
				}()

				require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "using bad creds should return unauthorized")
				if ss.auth.UserFromHeader == "" {
					wwwAuthHeader := resp.Header.Get("WWW-Authenticate")
					require.NotEmpty(t, wwwAuthHeader, "resp should contain WWW-Authtentication header")
					require.Contains(t, wwwAuthHeader, fmt.Sprintf("realm=%q", ss.auth.Realm), "WWW-Authtentication header should contain relam")
				}
			})

			t.Run("GoodCreds", func(t *testing.T) {
				client := &http.Client{}
				req, err := http.NewRequest("GET", url, nil)
				require.NoError(t, err)

				if ss.user != "" {
					req.SetBasicAuth(ss.user, ss.pass)
				}

				if ss.auth.UserFromHeader != "" {
					req.Header.Set(ss.auth.UserFromHeader, ss.remoteUser)
				}

				resp, err := client.Do(req)
				require.NoError(t, err)
				defer func() {
					_ = resp.Body.Close()
				}()

				require.Equal(t, http.StatusOK, resp.StatusCode, "using good creds should return ok")

				if ss.expectedUser != "" {
					testExpectRespBody(t, resp, []byte(ss.expectedUser))
				} else {
					testExpectRespBody(t, resp, expected)
				}
			})

			// OPTIONS is not exempt from authentication: a handler
			// may reveal information about the path in its answer
			t.Run("NoCredsOPTIONS", func(t *testing.T) {
				client := &http.Client{}
				req, err := http.NewRequest("OPTIONS", url, nil)
				require.NoError(t, err)

				resp, err := client.Do(req)
				require.NoError(t, err)
				defer func() {
					_ = resp.Body.Close()
				}()

				require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "OPTIONS with no creds should return unauthorized")
			})

			// A CORS preflight is only exempt when CORS is enabled
			// which it isn't for these servers
			t.Run("NoCredsPreflight", func(t *testing.T) {
				client := &http.Client{}
				req, err := http.NewRequest("OPTIONS", url, nil)
				require.NoError(t, err)
				req.Header.Set("Origin", "http://test.rclone.org")
				req.Header.Set("Access-Control-Request-Method", "GET")

				resp, err := client.Do(req)
				require.NoError(t, err)
				defer func() {
					_ = resp.Body.Close()
				}()

				require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "preflight with no creds and no CORS should return unauthorized")
			})
		})
	}
}

// authTime returns the average time handler takes to reject user with
// a wrong password.
//
// It times many attempts with testing.Benchmark rather than timing them
// one at a time as a single rejection can take less than the resolution
// of the clock on Windows.
func authTime(t *testing.T, handler http.Handler, user string) time.Duration {
	t.Helper()
	reject := func() int {
		req := httptest.NewRequest("GET", "/", nil)
		req.SetBasicAuth(user, "definitely-wrong-password")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}
	require.Equal(t, http.StatusUnauthorized, reject())
	result := testing.Benchmark(func(b *testing.B) {
		for b.Loop() {
			reject()
		}
	})
	return time.Duration(result.NsPerOp())
}

// Rejecting an unknown user must take about as long as rejecting a
// known user with a wrong password otherwise the timing reveals which
// users exist.
func TestMiddlewareAuthHtpasswdUnknownUserTiming(t *testing.T) {
	handler := MiddlewareAuthHtpasswd("./testdata/.htpasswd", "test")(testEchoHandler([]byte("ok")))
	known := authTime(t, handler, "bcrypt")
	unknown := authTime(t, handler, "nosuchuser")
	assert.Greater(t, unknown, known/4, "unknown user rejected in %v but known user in %v", unknown, known)
}

// As TestMiddlewareAuthHtpasswdUnknownUserTiming but for --user/--pass
func TestMiddlewareAuthBasicUnknownUserTiming(t *testing.T) {
	handler := MiddlewareAuthBasic("user", "pass", "test", "dlPL2MqE")(testEchoHandler([]byte("ok")))
	known := authTime(t, handler, "user")
	unknown := authTime(t, handler, "nosuchuser")
	assert.Greater(t, unknown, known/4, "unknown user rejected in %v but known user in %v", unknown, known)

	req := httptest.NewRequest("GET", "/", nil)
	req.SetBasicAuth("user", "pass")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestMiddlewareAuthBasicEmptyPassWarning(t *testing.T) {
	capture := func(pass string) string {
		var buf bytes.Buffer
		fs.SetLogger(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		defer fs.SetLogger(slog.Default().Handler())
		_ = MiddlewareAuthBasic("user", pass, "test", "dlPL2MqE")
		return buf.String()
	}
	assert.Contains(t, capture(""), "--pass is empty")
	assert.NotContains(t, capture("pass"), "--pass is empty")
}

// An unknown user must never be authenticated by the decoy secret
func TestMiddlewareAuthHtpasswdUnknownUser(t *testing.T) {
	handler := MiddlewareAuthHtpasswd("./testdata/.htpasswd", "test")(testEchoHandler([]byte("ok")))
	for _, pass := range []string{"", "bcrypt", "md5", "sha"} {
		req := httptest.NewRequest("GET", "/", nil)
		req.SetBasicAuth("nosuchuser", pass)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, pass)
	}
}

// A request arriving over a plain HTTP listener has no TLS state so it can't
// carry a client certificate and must be rejected.
func TestMiddlewareAuthCertificateUserNoTLS(t *testing.T) {
	handler := MiddlewareAuthCertificateUser()(testEchoHandler([]byte("ok")))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("GET", "http://example.com/", nil))
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestMiddlewareAuthCertificateUser(t *testing.T) {
	serverCertBytes := testReadTestdataFile(t, "local.crt")
	serverKeyBytes := testReadTestdataFile(t, "local.key")
	clientCertBytes := testReadTestdataFile(t, "client.crt")
	clientKeyBytes := testReadTestdataFile(t, "client.key")
	clientCert, err := tls.X509KeyPair(clientCertBytes, clientKeyBytes)
	require.NoError(t, err)
	emptyCertBytes := testReadTestdataFile(t, "emptyclient.crt")
	emptyKeyBytes := testReadTestdataFile(t, "emptyclient.key")
	emptyCert, err := tls.X509KeyPair(emptyCertBytes, emptyKeyBytes)
	require.NoError(t, err)
	invalidCert, err := tls.X509KeyPair(serverCertBytes, serverKeyBytes)
	require.NoError(t, err)

	// withExtra returns cert with the leaf of extra sent after its own chain
	withExtra := func(cert, extra tls.Certificate) tls.Certificate {
		cert.Certificate = append(slices.Clone(cert.Certificate), extra.Certificate[0])
		return cert
	}
	// Check the extra certificate does carry a name to be ignored
	extraLeaf, err := x509.ParseCertificate(invalidCert.Certificate[0])
	require.NoError(t, err)
	require.NotEmpty(t, extraLeaf.Subject.CommonName)
	require.NotEqual(t, "rclone-dev-client", extraLeaf.Subject.CommonName)

	servers := []struct {
		name        string
		wantErr     bool
		status      int
		result      string
		http        Config
		auth        AuthConfig
		clientCerts []tls.Certificate
	}{
		{
			name:    "Missing",
			wantErr: true,
			http: Config{
				ListenAddr:    []string{"127.0.0.1:0"},
				TLSCertBody:   serverCertBytes,
				TLSKeyBody:    serverKeyBytes,
				MinTLSVersion: "tls1.0",
				ClientCA:      "./testdata/client-ca.crt",
			},
		},
		{
			name:        "Invalid",
			wantErr:     true,
			clientCerts: []tls.Certificate{invalidCert},
			http: Config{
				ListenAddr:    []string{"127.0.0.1:0"},
				TLSCertBody:   serverCertBytes,
				TLSKeyBody:    serverKeyBytes,
				MinTLSVersion: "tls1.0",
				ClientCA:      "./testdata/client-ca.crt",
			},
		},
		{
			name:        "EmptyCommonName",
			status:      http.StatusUnauthorized,
			result:      fmt.Sprintf("%s\n", http.StatusText(http.StatusUnauthorized)),
			clientCerts: []tls.Certificate{emptyCert},
			http: Config{
				ListenAddr:    []string{"127.0.0.1:0"},
				TLSCertBody:   serverCertBytes,
				TLSKeyBody:    serverKeyBytes,
				MinTLSVersion: "tls1.0",
				ClientCA:      "./testdata/client-ca.crt",
			},
		},
		{
			// The name must not come from a certificate sent after
			// the leaf as it doesn't have to be verified
			name:        "EmptyCommonName/ExtraCert",
			status:      http.StatusUnauthorized,
			result:      fmt.Sprintf("%s\n", http.StatusText(http.StatusUnauthorized)),
			clientCerts: []tls.Certificate{withExtra(emptyCert, invalidCert)},
			http: Config{
				ListenAddr:    []string{"127.0.0.1:0"},
				TLSCertBody:   serverCertBytes,
				TLSKeyBody:    serverKeyBytes,
				MinTLSVersion: "tls1.0",
				ClientCA:      "./testdata/client-ca.crt",
			},
		},
		{
			name:        "Valid/ExtraCert",
			status:      http.StatusOK,
			result:      "rclone-dev-client",
			clientCerts: []tls.Certificate{withExtra(clientCert, invalidCert)},
			http: Config{
				ListenAddr:    []string{"127.0.0.1:0"},
				TLSCertBody:   serverCertBytes,
				TLSKeyBody:    serverKeyBytes,
				MinTLSVersion: "tls1.0",
				ClientCA:      "./testdata/client-ca.crt",
			},
		},
		{
			name:        "Valid",
			status:      http.StatusOK,
			result:      "rclone-dev-client",
			clientCerts: []tls.Certificate{clientCert},
			http: Config{
				ListenAddr:    []string{"127.0.0.1:0"},
				TLSCertBody:   serverCertBytes,
				TLSKeyBody:    serverKeyBytes,
				MinTLSVersion: "tls1.0",
				ClientCA:      "./testdata/client-ca.crt",
			},
		},
		{
			name:        "CustomAuth/Invalid",
			status:      http.StatusUnauthorized,
			result:      fmt.Sprintf("%d %s\n", http.StatusUnauthorized, http.StatusText(http.StatusUnauthorized)),
			clientCerts: []tls.Certificate{clientCert},
			http: Config{
				ListenAddr:    []string{"127.0.0.1:0"},
				TLSCertBody:   serverCertBytes,
				TLSKeyBody:    serverKeyBytes,
				MinTLSVersion: "tls1.0",
				ClientCA:      "./testdata/client-ca.crt",
			},
			auth: AuthConfig{
				Realm: "test",
				CustomAuthFn: func(_ *http.Request, user, pass string) (value any, err error) {
					if user == "custom" && pass == "custom" {
						return true, nil
					}
					return nil, errors.New("invalid credentials")
				},
			},
		},
		{
			name:        "CustomAuth/Valid",
			status:      http.StatusOK,
			result:      "rclone-dev-client",
			clientCerts: []tls.Certificate{clientCert},
			http: Config{
				ListenAddr:    []string{"127.0.0.1:0"},
				TLSCertBody:   serverCertBytes,
				TLSKeyBody:    serverKeyBytes,
				MinTLSVersion: "tls1.0",
				ClientCA:      "./testdata/client-ca.crt",
			},
			auth: AuthConfig{
				Realm: "test",
				CustomAuthFn: func(_ *http.Request, user, pass string) (value any, err error) {
					fmt.Println("CUSTOMAUTH", user, pass)
					if user == "rclone-dev-client" && pass == "" {
						return true, nil
					}
					return nil, errors.New("invalid credentials")
				},
			},
		},
	}

	for _, ss := range servers {
		t.Run(ss.name, func(t *testing.T) {
			s, err := NewServer(context.Background(), WithConfig(ss.http), WithAuth(ss.auth))
			require.NoError(t, err)
			defer func() {
				require.NoError(t, s.Shutdown())
			}()

			s.Router().Mount("/", testAuthUserHandler())
			s.Serve()

			url := testGetServerURL(t, s)
			client := &http.Client{
				Transport: &http.Transport{
					TLSClientConfig: &tls.Config{
						Certificates:       ss.clientCerts,
						InsecureSkipVerify: true,
					},
				},
			}
			req, err := http.NewRequest("GET", url, nil)
			require.NoError(t, err)

			resp, err := client.Do(req)
			if ss.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			defer func() {
				_ = resp.Body.Close()
			}()

			require.Equal(t, ss.status, resp.StatusCode, fmt.Sprintf("should return status %d", ss.status))

			testExpectRespBody(t, resp, []byte(ss.result))
		})
	}

}

var _testCORSHeaderKeys = []string{
	"Access-Control-Allow-Origin",
	"Access-Control-Allow-Headers",
	"Access-Control-Allow-Methods",
}

func TestMiddlewareCORS(t *testing.T) {
	servers := []struct {
		name    string
		http    Config
		tryRoot bool
		method  string
		status  int
	}{
		{
			name: "CustomOrigin",
			http: Config{
				ListenAddr:  []string{"127.0.0.1:0"},
				AllowOrigin: "http://test.rclone.org",
			},
			method: "GET",
			status: http.StatusOK,
		},
		{
			name: "WithBaseURL",
			http: Config{
				ListenAddr:  []string{"127.0.0.1:0"},
				AllowOrigin: "http://test.rclone.org",
				BaseURL:     "/baseurl/",
			},
			method: "GET",
			status: http.StatusOK,
		},
		{
			name: "WithBaseURLTryRootGET",
			http: Config{
				ListenAddr:  []string{"127.0.0.1:0"},
				AllowOrigin: "http://test.rclone.org",
				BaseURL:     "/baseurl/",
			},
			method:  "GET",
			status:  http.StatusNotFound,
			tryRoot: true,
		},
		{
			name: "WithBaseURLTryRootOPTIONS",
			http: Config{
				ListenAddr:  []string{"127.0.0.1:0"},
				AllowOrigin: "http://test.rclone.org",
				BaseURL:     "/baseurl/",
			},
			method:  "OPTIONS",
			status:  http.StatusOK,
			tryRoot: true,
		},
	}

	for _, ss := range servers {
		t.Run(ss.name, func(t *testing.T) {
			s, err := NewServer(context.Background(), WithConfig(ss.http))
			require.NoError(t, err)
			defer func() {
				require.NoError(t, s.Shutdown())
			}()

			expected := []byte("data")
			s.Router().Mount("/", testEchoHandler(expected))
			s.Serve()

			url := testGetServerURL(t, s)
			// Try the query on the root, ignoring the baseURL
			if ss.tryRoot {
				slash := strings.LastIndex(url[:len(url)-1], "/")
				url = url[:slash+1]
			}

			client := &http.Client{}
			req, err := http.NewRequest(ss.method, url, nil)
			require.NoError(t, err)

			resp, err := client.Do(req)
			require.NoError(t, err)
			defer func() {
				_ = resp.Body.Close()
			}()

			require.Equal(t, ss.status, resp.StatusCode, "should return expected error code")

			if ss.status == http.StatusNotFound {
				return
			}
			testExpectRespBody(t, resp, expected)

			for _, key := range _testCORSHeaderKeys {
				require.Contains(t, resp.Header, key, "CORS headers should be sent")
			}

			expectedOrigin := url
			if ss.http.AllowOrigin != "" {
				expectedOrigin = ss.http.AllowOrigin
			}
			require.Equal(t, expectedOrigin, resp.Header.Get("Access-Control-Allow-Origin"), "allow origin should match")
		})
	}
}

func TestMiddlewareCORSEmptyOrigin(t *testing.T) {
	servers := []struct {
		name string
		http Config
	}{
		{
			name: "EmptyOrigin",
			http: Config{
				ListenAddr:  []string{"127.0.0.1:0"},
				AllowOrigin: "",
			},
		},
	}

	for _, ss := range servers {
		t.Run(ss.name, func(t *testing.T) {
			s, err := NewServer(context.Background(), WithConfig(ss.http))
			require.NoError(t, err)
			defer func() {
				require.NoError(t, s.Shutdown())
			}()

			expected := []byte("data")
			s.Router().Mount("/", testEchoHandler(expected))
			s.Serve()

			url := testGetServerURL(t, s)

			client := &http.Client{}
			req, err := http.NewRequest("GET", url, nil)
			require.NoError(t, err)

			resp, err := client.Do(req)
			require.NoError(t, err)
			defer func() {
				_ = resp.Body.Close()
			}()

			require.Equal(t, http.StatusOK, resp.StatusCode, "should return ok")

			testExpectRespBody(t, resp, expected)

			for _, key := range _testCORSHeaderKeys {
				require.NotContains(t, resp.Header, key, "CORS headers should not be sent")
			}
		})
	}
}

func TestMiddlewareAuthGetUserFromHeader(t *testing.T) {
	tests := []struct {
		name         string
		expectedUser string
		headerUser   string
		status       int
	}{
		{name: "header-only", headerUser: "any-valid-user", status: http.StatusOK},
		{name: "configured", expectedUser: "header-user", headerUser: "header-user", status: http.StatusOK},
		{name: "mismatch", expectedUser: "header-user", headerUser: "other-user", status: http.StatusUnauthorized},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			middleware := MiddlewareAuthGetUserFromHeader("X-Remote-User")
			if test.expectedUser != "" {
				middleware = MiddlewareAuthGetUserFromHeaderValue("X-Remote-User", test.expectedUser)
			}
			handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("X-Remote-User", test.headerUser)
			resp := httptest.NewRecorder()

			handler.ServeHTTP(resp, req)
			require.Equal(t, test.status, resp.Code)
		})
	}
}

func TestMiddlewareCORSWithAuth(t *testing.T) {
	authServers := []struct {
		name string
		http Config
		auth AuthConfig
	}{
		{
			name: "Basic",
			http: Config{
				ListenAddr:  []string{"127.0.0.1:0"},
				AllowOrigin: "http://test.rclone.org",
			},
			auth: AuthConfig{
				Realm:     "test",
				BasicUser: "test_user",
				BasicPass: "test_pass",
			},
		},
		{
			name: "Custom",
			http: Config{
				ListenAddr:  []string{"127.0.0.1:0"},
				AllowOrigin: "http://test.rclone.org",
			},
			auth: AuthConfig{
				Realm: "test",
				CustomAuthFn: func(r *http.Request, user, pass string) (value any, err error) {
					if user == "test_user" && pass == "test_pass" {
						return true, nil
					}
					return nil, errors.New("invalid credentials")
				},
			},
		},
		{
			name: "UserFromHeader",
			http: Config{
				ListenAddr:  []string{"127.0.0.1:0"},
				AllowOrigin: "http://test.rclone.org",
			},
			auth: AuthConfig{
				Realm:               "test",
				UserFromHeader:      "X-Remote-User",
				UserFromHeaderValue: "test_user",
			},
		},
	}

	for _, ss := range authServers {
		t.Run(ss.name, func(t *testing.T) {
			s, err := NewServer(context.Background(), WithConfig(ss.http), WithAuth(ss.auth))
			require.NoError(t, err)
			defer func() {
				require.NoError(t, s.Shutdown())
			}()

			s.Router().Mount("/", testEchoHandler([]byte("secret-page")))
			s.Serve()

			url := testGetServerURL(t, s)

			doOPTIONS := func(t *testing.T, setup func(req *http.Request)) *http.Response {
				req, err := http.NewRequest("OPTIONS", url, nil)
				require.NoError(t, err)
				if setup != nil {
					setup(req)
				}
				resp, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				t.Cleanup(func() {
					_ = resp.Body.Close()
				})
				return resp
			}

			preflight := func(req *http.Request) {
				req.Header.Set("Origin", ss.http.AllowOrigin)
				req.Header.Set("Access-Control-Request-Method", "GET")
			}

			// checkPreflight checks resp was answered by the CORS
			// middleware and never reached the handler behind it
			checkPreflight := func(t *testing.T, resp *http.Response) {
				require.Equal(t, http.StatusOK, resp.StatusCode, "preflight OPTIONS should return ok")
				testExpectRespBody(t, resp, []byte{})
				for _, key := range _testCORSHeaderKeys {
					require.Contains(t, resp.Header, key, "CORS headers should be sent")
				}
				require.Equal(t, ss.http.AllowOrigin, resp.Header.Get("Access-Control-Allow-Origin"), "allow origin should match")
			}

			// A browser preflight can't carry credentials so it
			// must succeed without them
			t.Run("PreflightNoCreds", func(t *testing.T) {
				checkPreflight(t, doOPTIONS(t, preflight))
			})

			// A proxy in front of the browser may stamp an
			// Authorization header the server can't check onto the
			// preflight, which mustn't stop it succeeding
			t.Run("PreflightIgnoresAuthorization", func(t *testing.T) {
				checkPreflight(t, doOPTIONS(t, func(req *http.Request) {
					preflight(req)
					req.Header.Set("Authorization", "Bearer not-checked-here")
				}))
				checkPreflight(t, doOPTIONS(t, func(req *http.Request) {
					preflight(req)
					req.SetBasicAuth("test_user", "wrong")
				}))
				checkPreflight(t, doOPTIONS(t, func(req *http.Request) {
					preflight(req)
					req.SetBasicAuth("test_user", "test_pass")
				}))
			})

			// Any other OPTIONS is authenticated like any other
			// request as the handler's answer may reveal
			// information about the path
			t.Run("OPTIONSNoCreds", func(t *testing.T) {
				resp := doOPTIONS(t, nil)
				require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "OPTIONS with no creds should return unauthorized")
			})

			t.Run("OPTIONSGoodCreds", func(t *testing.T) {
				resp := doOPTIONS(t, func(req *http.Request) {
					if ss.auth.UserFromHeader != "" {
						req.Header.Set(ss.auth.UserFromHeader, "test_user")
					} else {
						req.SetBasicAuth("test_user", "test_pass")
					}
				})
				require.Equal(t, http.StatusOK, resp.StatusCode, "OPTIONS with good creds should return ok")
				testExpectRespBody(t, resp, []byte("secret-page"))
			})
		})
	}
}

func TestMiddlewareLoopbackHost(t *testing.T) {
	loopback := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1234}
	loopback6 := &net.TCPAddr{IP: net.IPv6loopback, Port: 1234}
	lan := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1234}
	unix := &net.UnixAddr{Name: "/tmp/rclone.sock", Net: "unix"}
	for _, test := range []struct {
		name      string
		localAddr net.Addr
		tls       bool
		allowHost []string
		host      string
		status    int
	}{
		{name: "IPv4", host: "127.0.0.1:1234", status: http.StatusOK},
		{name: "IPv4NoPort", host: "127.0.0.1", status: http.StatusOK},
		{name: "IPv6", host: "[::1]:1234", status: http.StatusOK},
		{name: "IPv6NoPort", host: "[::1]", status: http.StatusOK},
		{name: "IPv6Zone", host: "[::1%25lo]:1234", status: http.StatusOK},
		{name: "OtherIP", host: "192.0.2.1:1234", status: http.StatusOK},
		{name: "localhost", host: "localhost:1234", status: http.StatusOK},
		{name: "LOCALHOST.", host: "LOCALHOST.:1234", status: http.StatusOK},
		{name: "SubLocalhost", host: "app.localhost:1234", status: http.StatusOK},
		{name: "Rebind", host: "rebind.evil.example:1234", status: http.StatusForbidden},
		{name: "RebindNoPort", host: "rebind.evil.example", status: http.StatusForbidden},
		{name: "RebindIPv6", localAddr: loopback6, host: "rebind.evil.example:1234", status: http.StatusForbidden},
		{name: "FakeLocalhost", host: "localhost.evil.example", status: http.StatusForbidden},
		{name: "AllowHost", allowHost: []string{"myhost.example"}, host: "MyHost.example:1234", status: http.StatusOK},
		{name: "AllowHostOther", allowHost: []string{"myhost.example"}, host: "rebind.evil.example:1234", status: http.StatusForbidden},
		{name: "AllowHostWithPort", allowHost: []string{"myhost.example:1234"}, host: "myhost.example:1234", status: http.StatusOK},
		{name: "AllowHostWithDot", allowHost: []string{"MyHost.example."}, host: "myhost.example:1234", status: http.StatusOK},
		{name: "TLS", tls: true, host: "rebind.evil.example:1234", status: http.StatusOK},
		{name: "LAN", localAddr: lan, host: "myhost.example:1234", status: http.StatusOK},
		{name: "Unix", localAddr: unix, host: "myhost.example", status: http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			localAddr := test.localAddr
			if localAddr == nil {
				localAddr = loopback
			}
			req := httptest.NewRequest("GET", "http://"+test.host+"/", nil)
			req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, localAddr))
			if test.tls {
				req.TLS = &tls.ConnectionState{}
			}
			w := httptest.NewRecorder()
			handler := MiddlewareLoopbackHost(test.allowHost, "--allow-host")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			handler.ServeHTTP(w, req)
			assert.Equal(t, test.status, w.Code)
			if test.status == http.StatusForbidden {
				assert.Contains(t, w.Body.String(), "--allow-host")
			}
		})
	}
}

func TestMiddlewareResponseHeaders(t *testing.T) {
	servers := []struct {
		name   string
		http   Config
		header http.Header
	}{
		{
			name: "SingleHeader",
			http: Config{
				ListenAddr:      []string{"127.0.0.1:0"},
				ResponseHeaders: []string{"X-Test-Header: test-value"},
			},
			header: http.Header{
				"X-Test-Header": []string{"test-value"},
			},
		},
		{
			name: "MultipleHeaders",
			http: Config{
				ListenAddr:      []string{"127.0.0.1:0"},
				ResponseHeaders: []string{"X-Header-One: one", "X-Header-Two: two"},
			},
			header: http.Header{
				"X-Header-One": []string{"one"},
				"X-Header-Two": []string{"two"},
			},
		},
	}

	for _, ss := range servers {
		t.Run(ss.name, func(t *testing.T) {
			s, err := NewServer(context.Background(), WithConfig(ss.http))
			require.NoError(t, err)
			defer func() {
				require.NoError(t, s.Shutdown())
			}()

			expected := []byte("header-test")
			s.Router().Mount("/", testEchoHandler(expected))
			s.Serve()

			url := testGetServerURL(t, s)
			client := &http.Client{}
			req, err := http.NewRequest("GET", url, nil)
			require.NoError(t, err)

			resp, err := client.Do(req)
			require.NoError(t, err)
			defer func() {
				_ = resp.Body.Close()
			}()

			require.Equal(t, http.StatusOK, resp.StatusCode, "should return ok")
			testExpectRespBody(t, resp, expected)

			for key, vals := range ss.header {
				require.Contains(t, resp.Header, key, "response should contain custom header")
				require.Equal(t, vals, resp.Header.Values(key), "header value should match")
			}
		})
	}
}

func TestParseAuthorization(t *testing.T) {
	for _, test := range []struct {
		header string
		user   string
		pass   string
		ok     bool
	}{
		{"", "", "", false},
		{"Basic dXNlcjpwYXNz", "user", "pass", true},
		// The auth scheme is case-insensitive (RFC 7617 section 2, RFC 9110 section 11.1)
		{"basic dXNlcjpwYXNz", "user", "pass", true},
		{"BASIC dXNlcjpwYXNz", "user", "pass", true},
		{"Basic dXNlcjo=", "user", "", true},
		{"Basic dXNlcg==", "user", "", false},
		{"Basic !!!", "", "", false},
		{"Bearer dXNlcjpwYXNz", "", "", false},
		{"Basicx dXNlcjpwYXNz", "", "", false},
	} {
		t.Run(test.header, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/", nil)
			if test.header != "" {
				r.Header.Set("Authorization", test.header)
			}
			user, pass, ok := parseAuthorization(r)
			require.Equal(t, test.ok, ok)
			if test.ok {
				require.Equal(t, test.user, user)
				require.Equal(t, test.pass, pass)
			}
		})
	}
}

// A user verified by a client certificate or by a trusted header must not be
// able to become another user with an Authorization header.
func TestMiddlewareAuthCustomUserFromContext(t *testing.T) {
	const verified = "rclone-dev-client"
	basic := func(userPass string) string {
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(userPass))
	}
	clientCert, err := tls.LoadX509KeyPair("./testdata/client.crt", "./testdata/client.key")
	require.NoError(t, err)

	servers := []struct {
		name string
		http Config
		auth AuthConfig
	}{{
		name: "Certificate",
		http: Config{
			ListenAddr:    []string{"127.0.0.1:0"},
			TLSCertBody:   testReadTestdataFile(t, "local.crt"),
			TLSKeyBody:    testReadTestdataFile(t, "local.key"),
			MinTLSVersion: "tls1.0",
			ClientCA:      "./testdata/client-ca.crt",
		},
	}, {
		name: "Header",
		http: Config{
			ListenAddr: []string{"127.0.0.1:0"},
		},
		auth: AuthConfig{UserFromHeader: "X-Remote-User"},
	}}
	// The custom function is used instead of these so setting them
	// must not stop the user being verified
	for _, ss := range slices.Clone(servers) {
		withUser := ss
		withUser.name += "/User"
		withUser.auth.BasicUser = "user"
		withUser.auth.BasicPass = "pass"
		withHtPasswd := ss
		withHtPasswd.name += "/HtPasswd"
		withHtPasswd.auth.HtPasswd = "./testdata/.htpasswd"
		servers = append(servers, withUser, withHtPasswd)
	}
	tests := []struct {
		name          string
		authorization string
		wantPass      string
		refused       bool
	}{
		{name: "None"},
		{name: "SameUser", authorization: basic(verified + ":pass"), wantPass: "pass"},
		{name: "SameUserEmptyPass", authorization: basic(verified + ":")},
		{name: "OtherUser", authorization: basic("victim:pass"), refused: true},
		{name: "OtherUserEmptyPass", authorization: basic("victim:"), refused: true},
		{name: "OtherCase", authorization: basic("RCLONE-DEV-CLIENT:"), refused: true},
		{name: "EmptyUser", authorization: basic(":"), refused: true},
		{name: "LowerCaseScheme", authorization: strings.Replace(basic("victim:"), "Basic", "basic", 1), refused: true},
		{name: "NoColon", authorization: basic("victim")},
		{name: "BadBase64", authorization: "Basic !!!"},
		{name: "Bearer", authorization: "Bearer victim"},
	}
	for _, ss := range servers {
		t.Run(ss.name, func(t *testing.T) {
			// Accept anything as a program which relies on the
			// user having been verified does
			var logins []string
			ss.auth.CustomAuthFn = func(_ *http.Request, user, pass string) (any, error) {
				logins = append(logins, user+":"+pass)
				return true, nil
			}
			s, err := NewServer(context.Background(), WithConfig(ss.http), WithAuth(ss.auth))
			require.NoError(t, err)
			defer func() {
				require.NoError(t, s.Shutdown())
			}()
			s.Router().Mount("/", testEchoHandler([]byte("ok")))
			s.Serve()
			url := testGetServerURL(t, s)
			client := &http.Client{
				Transport: &http.Transport{
					DisableKeepAlives: true,
					TLSClientConfig: &tls.Config{
						Certificates:       []tls.Certificate{clientCert},
						InsecureSkipVerify: true,
					},
				},
			}
			for _, test := range tests {
				t.Run(test.name, func(t *testing.T) {
					logins = nil
					req, err := http.NewRequest("GET", url, nil)
					require.NoError(t, err)
					if ss.auth.UserFromHeader != "" {
						req.Header.Set(ss.auth.UserFromHeader, verified)
					}
					if test.authorization != "" {
						req.Header.Set("Authorization", test.authorization)
					}
					resp, err := client.Do(req)
					require.NoError(t, err)
					require.NoError(t, resp.Body.Close())
					if test.refused {
						assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
						assert.Empty(t, logins)
						return
					}
					assert.Equal(t, http.StatusOK, resp.StatusCode)
					assert.Equal(t, []string{verified + ":" + test.wantPass}, logins)
				})
			}
		})
	}
}
