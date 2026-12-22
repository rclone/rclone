package fshttp

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/lib/rest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/youmark/pkcs8"
	"moul.io/http2curl/v2"
)

func TestCleanAuth(t *testing.T) {
	for _, test := range []struct {
		in   string
		want string
	}{
		{"", ""},
		{"floo", "floo"},
		{"Authorization: ", "Authorization: "},
		{"Authorization: \n", "Authorization: \n"},
		{"Authorization: A", "Authorization: X"},
		{"Authorization: A\n", "Authorization: X\n"},
		{"Authorization: AAAA", "Authorization: XXXX"},
		{"Authorization: AAAA\n", "Authorization: XXXX\n"},
		{"Authorization: AAAAA", "Authorization: XXXX"},
		{"Authorization: AAAAA\n", "Authorization: XXXX\n"},
		{"Authorization: AAAA\n", "Authorization: XXXX\n"},
		{"Authorization: AAAAAAAAA\nPotato: Help\n", "Authorization: XXXX\nPotato: Help\n"},
		{"Sausage: 1\nAuthorization: AAAAAAAAA\nPotato: Help\n", "Sausage: 1\nAuthorization: XXXX\nPotato: Help\n"},
	} {
		got := string(cleanAuth([]byte(test.in), authBufs[0]))
		assert.Equal(t, test.want, got, test.in)
	}
}

func TestCleanAuths(t *testing.T) {
	for _, test := range []struct {
		in   string
		want string
	}{
		{"", ""},
		{"floo", "floo"},
		{"Authorization: AAAAAAAAA\nPotato: Help\n", "Authorization: XXXX\nPotato: Help\n"},
		{"X-Auth-Token: AAAAAAAAA\nPotato: Help\n", "X-Auth-Token: XXXX\nPotato: Help\n"},
		{"X-Auth-Token: AAAAAAAAA\nAuthorization: AAAAAAAAA\nPotato: Help\n", "X-Auth-Token: XXXX\nAuthorization: XXXX\nPotato: Help\n"},
	} {
		got := string(cleanAuths([]byte(test.in)))
		assert.Equal(t, test.want, got, test.in)
	}
}

func TestCleanCurl(t *testing.T) {
	for _, test := range []struct {
		in   []string
		want []string
	}{{
		[]string{""},
		[]string{""},
	}, {
		[]string{"floo"},
		[]string{"floo"},
	}, {
		[]string{"'Authorization: AAAAAAAAA'", "'Potato: Help'", ""},
		[]string{"'Authorization: XXXX'", "'Potato: Help'", ""},
	}, {
		[]string{"'X-Auth-Token: AAAAAAAAA'", "'Potato: Help'", ""},
		[]string{"'X-Auth-Token: XXXX'", "'Potato: Help'", ""},
	}, {
		[]string{"'X-Auth-Token: AAAAAAAAA'", "'Authorization: AAAAAAAAA'", "'Potato: Help'", ""},
		[]string{"'X-Auth-Token: XXXX'", "'Authorization: XXXX'", "'Potato: Help'", ""},
	}} {
		in := http2curl.CurlCommand(test.in)
		cleanCurl(&in)
		assert.Equal(t, test.want, test.in, test.in)
	}
}

var certSerial = int64(0)

// Create a test certificate and key pair that is valid for a specific
// duration
func createTestCert(validity time.Duration) (keyPEM []byte, certPEM []byte, err error) {
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		return
	}
	keyBytes := x509.MarshalPKCS1PrivateKey(key)
	// PEM encoding of private key
	keyPEM = pem.EncodeToMemory(
		&pem.Block{
			Type:  "RSA PRIVATE KEY",
			Bytes: keyBytes,
		},
	)

	// Now create the certificate
	notBefore := time.Now()
	notAfter := notBefore.Add(validity).Add(expireWindow)

	certSerial += 1
	template := x509.Certificate{
		SerialNumber:          big.NewInt(certSerial),
		Subject:               pkix.Name{CommonName: "localhost"},
		SignatureAlgorithm:    x509.SHA256WithRSA,
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyAgreement | x509.KeyUsageKeyEncipherment | x509.KeyUsageDataEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	derBytes, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		return
	}

	certPEM = pem.EncodeToMemory(
		&pem.Block{
			Type:  "CERTIFICATE",
			Bytes: derBytes,
		},
	)
	return
}

func writeTestCert(t *testing.T, ci *fs.ConfigInfo, validity time.Duration) {
	keyPEM, certPEM, err := createTestCert(1 * time.Second)
	assert.NoError(t, err, "Cannot create test cert")
	err = os.WriteFile(ci.ClientCert, certPEM, 0666)
	assert.NoError(t, err, "Failed to write cert")
	err = os.WriteFile(ci.ClientKey, keyPEM, 0666)
	assert.NoError(t, err, "Failed to write key")
}

func TestCertificates(t *testing.T) {
	startTime := time.Now()
	// Starting a TLS server
	expectedSerial := int64(0)
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cert := r.TLS.PeerCertificates
		require.Greater(t, len(cert), 0, "No certificates received")
		expectedSerial += 1
		assert.Equal(t, expectedSerial, cert[0].SerialNumber.Int64(), "Did not get the correct serial number in certificate")
		// Check that the certificate hasn't expired. We cannot use cert validation
		// functions because those check for signature as well and our certificates
		// are not properly signed
		if time.Now().After(cert[0].NotAfter) {
			assert.Fail(t, "Certificate expired", "Certificate expires at %s, current time is %s", cert[0].NotAfter.Sub(startTime), time.Since(startTime))
		}

		// Write some test data to fulfill the request
		w.Header().Set("Content-Type", "text/plain")
		_, _ = fmt.Fprintln(w, "test data")
	}))
	defer ts.Close()
	// Modify servers config to request a client certificate
	// we cannot validate the certificate since we are not properly signing it
	ts.TLS.ClientAuth = tls.RequestClientCert

	// Set --client-cert and --client-key in config to
	// a pair of temp files
	// create a test cert/key pair and write it to the files
	// Use a private config so the cert paths don't leak into other tests
	ctx, ci := fs.AddConfig(context.TODO())
	// Create a test certificate and write it to a temp file
	ci.ClientCert = t.TempDir() + "client.cert"
	ci.ClientKey = t.TempDir() + "client.key"
	validity := 1 * time.Second
	writeTestCert(t, ci, validity)

	// Now create the client with the above settings
	// we need to disable TLS verification since we don't
	// care about server certificate
	client := NewClient(ctx)
	tt := client.Transport.(*Transport)
	tt.TLSClientConfig.InsecureSkipVerify = true

	// Now make requests, the first request should be within
	// the valid window
	_, err := client.Get(ts.URL)
	assert.NoError(t, err)

	// Wait for the 2* valid duration of the certificate so that has definitely expired
	time.Sleep(2 * validity)

	// Create a new cert and write it to files
	writeTestCert(t, ci, validity)

	// The new cert should be auto-loaded before we make this request
	_, err = client.Get(ts.URL)
	assert.NoError(t, err)
}

// Requests in parallel can reload an expired client certificate
// without a data race
func TestCertificatesParallel(t *testing.T) {
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	ts.TLS = &tls.Config{ClientAuth: tls.RequestClientCert}
	ts.StartTLS()
	defer ts.Close()

	ctx, ci := fs.AddConfig(context.Background())
	ci.InsecureSkipVerify = true
	dir := t.TempDir()
	ci.ClientCert = filepath.Join(dir, "client.cert")
	ci.ClientKey = filepath.Join(dir, "client.key")
	// Inside the expiry window so every request reloads it
	keyPEM, certPEM, err := createTestCert(-time.Second)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(ci.ClientCert, certPEM, 0666))
	require.NoError(t, os.WriteFile(ci.ClientKey, keyPEM, 0666))

	var wg sync.WaitGroup
	for range 4 {
		client := NewClient(ctx)
		wg.Go(func() {
			for range 5 {
				resp, err := client.Get(ts.URL)
				if assert.NoError(t, err) {
					_ = resp.Body.Close()
				}
			}
		})
	}
	wg.Wait()
}

// Bad TLS options give a fatal error from each request rather than
// ending the process
func TestTransportTLSErrors(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer ts.Close()
	ts.TLS.ClientAuth = tls.RequestClientCert
	dir := t.TempDir()
	keyPEM, certPEM, err := createTestCert(time.Hour)
	require.NoError(t, err)
	otherKeyPEM, _, err := createTestCert(time.Hour)
	require.NoError(t, err)
	write := func(name string, data []byte) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, data, 0o600))
		return path
	}
	certFile := write("cert.pem", certPEM)
	otherKeyFile := write("other.key", otherKeyPEM)
	notPEM := write("not.pem", []byte("not a certificate"))

	for _, test := range []struct {
		name string
		set  func(ci *fs.ConfigInfo)
		want string
	}{
		{"CertOnly", func(ci *fs.ConfigInfo) { ci.ClientCert = certFile }, "both --client-cert and --client-key"},
		{"MissingCert", func(ci *fs.ConfigInfo) {
			ci.ClientCert, ci.ClientKey = filepath.Join(dir, "missing"), otherKeyFile
		}, "--client-cert/--client-key"},
		{"Mismatched", func(ci *fs.ConfigInfo) { ci.ClientCert, ci.ClientKey = certFile, otherKeyFile }, "does not match"},
		{"MissingCA", func(ci *fs.ConfigInfo) { ci.CaCert = []string{filepath.Join(dir, "missing")} }, "--ca-cert"},
		{"BadCA", func(ci *fs.ConfigInfo) { ci.CaCert = []string{notPEM} }, "--ca-cert"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, ci := fs.AddConfig(context.Background())
			ci.InsecureSkipVerify = true
			test.set(ci)
			assert.ErrorContains(t, CheckTLS(ctx), test.want)
			resp, err := NewClient(ctx).Get(ts.URL)
			if resp != nil {
				_ = resp.Body.Close()
			}
			require.Error(t, err)
			assert.ErrorContains(t, err, test.want)
			assert.True(t, fserrors.IsFatalError(err), "error should be fatal: %v", err)
		})
	}

	t.Run("OK", func(t *testing.T) {
		ctx, ci := fs.AddConfig(context.Background())
		ci.ClientCert, ci.ClientKey = certFile, write("key.pem", keyPEM)
		assert.NoError(t, CheckTLS(ctx))
	})

	// A transport with a TLS error isn't kept, so fixing the file fixes it
	t.Run("Fixed", func(t *testing.T) {
		ctx, ci := fs.AddConfig(context.Background())
		ci.CaCert = []string{filepath.Join(dir, "later.pem")}
		assert.Error(t, NewTransport(ctx).err)
		write("later.pem", certPEM)
		assert.NoError(t, NewTransport(ctx).err)
	})
}

// A client certificate which can't be reloaded when it expires gives
// a fatal error from the request rather than ending the process
func TestTransportReloadError(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer ts.Close()
	ts.TLS.ClientAuth = tls.RequestClientCert
	ctx, ci := fs.AddConfig(context.Background())
	ci.InsecureSkipVerify = true
	dir := t.TempDir()
	ci.ClientCert = filepath.Join(dir, "client.cert")
	ci.ClientKey = filepath.Join(dir, "client.key")
	writeTestCert(t, ci, time.Second)
	client := NewClient(ctx)

	// Wait for it to expire, then break the key file
	time.Sleep(2 * time.Second)
	require.NoError(t, os.WriteFile(ci.ClientKey, []byte("broken"), 0o600))

	resp, err := client.Get(ts.URL)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)
	assert.ErrorContains(t, err, "--client-cert/--client-key")
	assert.True(t, fserrors.IsFatalError(err), "error should be fatal: %v", err)
}

// NewTransport must use the options in the context it is given, not
// those of an earlier caller.
func TestNewTransportUsesContext(t *testing.T) {
	ctx := context.Background()
	ctx1, ci1 := fs.AddConfig(ctx)
	ci1.InsecureSkipVerify = true
	ctx2, ci2 := fs.AddConfig(ctx)
	ci2.InsecureSkipVerify = false

	t1 := NewTransport(ctx1)
	t2 := NewTransport(ctx2)
	assert.True(t, t1.TLSClientConfig.InsecureSkipVerify)
	assert.False(t, t2.TLSClientConfig.InsecureSkipVerify)
}

// Transports made from the same config share their connections, but
// not their request filters
func TestNewTransportShared(t *testing.T) {
	ctx := context.Background()
	ctx1, ci1 := fs.AddConfig(ctx)
	ci1.UserAgent = "TestNewTransportShared"
	ctx2, ci2 := fs.AddConfig(ctx1)
	ci2.Timeout = fs.Duration(123 * time.Second)

	t1 := NewTransport(ctx1)
	t1again := NewClient(ctx1).Transport.(*Transport)
	t2 := NewTransport(ctx2)
	custom := NewTransportCustom(ctx1, func(*http.Transport) {})

	assert.Same(t, t1.Transport, t1again.Transport)
	assert.NotSame(t, t1.Transport, t2.Transport)
	assert.NotSame(t, t1.Transport, custom.Transport)

	t1.SetRequestFilter(func(req *http.Request) {})
	assert.NotNil(t, t1.filterRequest)
	assert.Nil(t, t1again.filterRequest)

	// Changing the config gives a new transport
	ci1.ConnectTimeout = fs.Duration(7 * time.Second)
	assert.NotSame(t, t1.Transport, NewTransport(ctx1).Transport)
}

func TestLoadKeyPair(t *testing.T) {
	keyPEM, certPEM, err := createTestCert(time.Hour)
	require.NoError(t, err)
	otherKeyPEM, _, err := createTestCert(time.Hour)
	require.NoError(t, err)

	const password = "potato"
	// encrypt returns keyPEM, a PKCS#1 key, re-encoded encrypted
	encrypt := func(keyPEM []byte, legacy bool) []byte {
		block, _ := pem.Decode(keyPEM)
		require.NotNil(t, block)
		if legacy {
			block, err := x509.EncryptPEMBlock(rand.Reader, block.Type, block.Bytes, []byte(password), x509.PEMCipherAES256) //nolint:staticcheck // testing legacy support
			require.NoError(t, err)
			return pem.EncodeToMemory(block)
		}
		key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		require.NoError(t, err)
		der, err := pkcs8.MarshalPrivateKey(key, []byte(password), nil)
		require.NoError(t, err)
		return pem.EncodeToMemory(&pem.Block{Type: "ENCRYPTED PRIVATE KEY", Bytes: der})
	}

	for _, test := range []struct {
		name     string
		keyPEM   []byte
		password string
		wantErr  string
	}{
		{"Plain", keyPEM, "", ""},
		{"PlainMismatch", otherKeyPEM, "", "does not match"},
		{"PKCS8Encrypted", encrypt(keyPEM, false), password, ""},
		{"PKCS8EncryptedMismatch", encrypt(otherKeyPEM, false), password, "does not match"},
		{"LegacyEncrypted", encrypt(keyPEM, true), password, ""},
		{"LegacyEncryptedMismatch", encrypt(otherKeyPEM, true), password, "does not match"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			certFile := filepath.Join(dir, "client.cert")
			keyFile := filepath.Join(dir, "client.key")
			require.NoError(t, os.WriteFile(certFile, certPEM, 0600))
			require.NoError(t, os.WriteFile(keyFile, test.keyPEM, 0600))
			password := test.password
			if password != "" {
				password = obscure.MustObscure(password)
			}

			cert, err := LoadKeyPair(certFile, keyFile, password)
			if test.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), test.wantErr)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, cert.Leaf)
			// Check the pair loaded is usable
			_, err = tls.X509KeyPair(certPEM, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: mustMarshalPKCS8(t, cert.PrivateKey)}))
			require.NoError(t, err)
		})
	}
}

func mustMarshalPKCS8(t *testing.T, key any) []byte {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return der
}

// TestRedirectStripsGlobalHeaders checks the headers set with --header
// are sent to the requested host and any redirect on it but not to
// another host the request is redirected to
func TestRedirectStripsGlobalHeaders(t *testing.T) {
	var got http.Header
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
	}))
	defer target.Close()

	var ts *httptest.Server
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same":
			http.Redirect(w, r, ts.URL+"/moved", http.StatusFound)
		case "/other":
			http.Redirect(w, r, target.URL+"/moved", http.StatusFound)
		case "/back":
			// Chain via the other host and back again
			http.Redirect(w, r, target.URL+"/bounce", http.StatusFound)
		default:
			got = r.Header.Clone()
		}
	}))
	defer ts.Close()
	// The other host bounces /bounce back to the original host
	target.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bounce" {
			http.Redirect(w, r, ts.URL+"/moved", http.StatusFound)
			return
		}
		got = r.Header.Clone()
	})

	ctx, ci := fs.AddConfig(context.Background())
	ci.Headers = []*fs.HTTPOption{{Key: "X-Potato", Value: "sausage"}}
	client := NewClient(ctx)

	for _, test := range []struct {
		path string
		want string
	}{
		{"/direct", "sausage"},
		{"/same", "sausage"},
		{"/other", ""},
		{"/back", ""},
	} {
		got = nil
		resp, err := client.Get(ts.URL + test.path)
		require.NoError(t, err, test.path)
		require.NoError(t, resp.Body.Close())
		require.NotNil(t, got, test.path)
		assert.Equal(t, test.want, got.Get("X-Potato"), test.path)
	}
}

// TestRedirectLeavesHost checks the redirect chain walk against
// synthetic chains, in particular that an HTTPS to HTTP downgrade
// which keeps the host and port counts as leaving the host.
func TestRedirectLeavesHost(t *testing.T) {
	// chain builds the linked list of requests net/http records
	// when following redirects, returning the last hop
	chain := func(urls ...string) *http.Request {
		var req *http.Request
		for _, u := range urls {
			next, err := http.NewRequest(http.MethodGet, u, nil)
			require.NoError(t, err)
			if req != nil {
				next.Response = &http.Response{Request: req}
			}
			req = next
		}
		return req
	}
	for _, test := range []struct {
		urls []string
		want bool
	}{
		{[]string{"https://a.test/"}, false},
		{[]string{"https://a.test/", "https://a.test/x"}, false},
		{[]string{"https://a.test/", "https://A.test:443/x"}, false},
		{[]string{"https://a.test/", "https://b.test/x"}, true},
		{[]string{"https://a.test/", "https://b.test/x", "https://a.test/y"}, true},
		{[]string{"https://a.test/", "http://a.test/x"}, true},
		{[]string{"https://a.test:8443/", "http://a.test:8443/x"}, true},
		{[]string{"https://a.test:8443/", "http://a.test:8443/x", "https://a.test:8443/y"}, true},
		{[]string{"http://a.test:8080/", "https://a.test:8080/x"}, false},
		{[]string{"http://a.test:8080/", "https://a.test:8080/x", "http://a.test:8080/y"}, false},
	} {
		assert.Equal(t, test.want, redirectLeavesHost(chain(test.urls...)), test.urls)
	}
}

// TestRedirectStripsGlobalHeadersOnDowngrade checks the headers set
// with --header are not sent over plaintext HTTP when an HTTPS
// request is redirected to an http:// URL with the same host and
// port and --allow-https-downgrade permits the redirect.
//
// The https:// request is made to the plain server's host and port
// with a TLS dialer which ignores the address and connects to the
// TLS server instead, so both hops share a host and port as they
// would in the wild.
func TestRedirectStripsGlobalHeadersOnDowngrade(t *testing.T) {
	var gotTLS, gotPlain http.Header
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPlain = r.Header.Clone()
	}))
	defer plain.Close()
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTLS = r.Header.Clone()
		http.Redirect(w, r, plain.URL+"/final", http.StatusFound)
	}))
	defer secure.Close()
	tlsConfig := secure.Client().Transport.(*http.Transport).TLSClientConfig

	ctx, ci := fs.AddConfig(context.Background())
	ci.Headers = []*fs.HTTPOption{{Key: "X-Potato", Value: "sausage"}}
	ci.AllowHTTPSDowngrade = true
	client := NewClientCustom(ctx, func(tr *http.Transport) {
		tr.DialTLSContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&tls.Dialer{Config: tlsConfig}).DialContext(ctx, network, secure.Listener.Addr().String())
		}
	})

	resp, err := client.Get("https" + strings.TrimPrefix(plain.URL, "http") + "/start")
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.NotNil(t, gotTLS)
	require.NotNil(t, gotPlain)
	assert.Equal(t, "sausage", gotTLS.Get("X-Potato"))
	assert.Equal(t, "", gotPlain.Get("X-Potato"))
}

// TestRefuseHTTPSDowngrade checks the transport refuses to follow a
// redirect from HTTPS to HTTP unless --allow-https-downgrade is set,
// whatever CheckRedirect policy the client uses.
func TestRefuseHTTPSDowngrade(t *testing.T) {
	var plainHits int
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainHits++
	}))
	defer plain.Close()
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/downgrade":
			http.Redirect(w, r, plain.URL+"/final", http.StatusFound)
		case "/secure":
			http.Redirect(w, r, "/final", http.StatusFound)
		}
	}))
	defer secure.Close()
	tlsConfig := secure.Client().Transport.(*http.Transport).TLSClientConfig

	for _, test := range []struct {
		name          string
		allow         bool
		checkRedirect func(req *http.Request, via []*http.Request) error
		path          string
		wantErr       bool
		wantPlainHits int
	}{
		{name: "Default", path: "/downgrade", wantErr: true},
		{name: "CustomCheckRedirect", checkRedirect: func(*http.Request, []*http.Request) error { return nil }, path: "/downgrade", wantErr: true},
		{name: "Allowed", allow: true, path: "/downgrade", wantPlainHits: 1},
		{name: "HTTPSToHTTPS", path: "/secure"},
	} {
		t.Run(test.name, func(t *testing.T) {
			plainHits = 0
			ctx, ci := fs.AddConfig(context.Background())
			ci.AllowHTTPSDowngrade = test.allow
			client := NewClientCustom(ctx, func(tr *http.Transport) {
				tr.TLSClientConfig = tlsConfig
			})
			if test.checkRedirect != nil {
				client.CheckRedirect = test.checkRedirect
			}
			resp, err := client.Get(secure.URL + test.path)
			if test.wantErr {
				require.Error(t, err)
				assert.ErrorIs(t, err, rest.ErrHTTPSDowngrade)
				assert.Contains(t, err.Error(), "--allow-https-downgrade")
			} else {
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
			}
			assert.Equal(t, test.wantPlainHits, plainHits)
		})
	}
}

// TestRefuseHTTPSDowngradeClosesBody checks the transport closes the
// request body when it refuses a redirect, as RoundTrip must.
func TestRefuseHTTPSDowngradeClosesBody(t *testing.T) {
	body := &closeRecorder{Reader: strings.NewReader("potato")}
	req, err := http.NewRequest(http.MethodPost, "http://a.test/x", body)
	require.NoError(t, err)
	origin, err := http.NewRequest(http.MethodPost, "https://a.test/", nil)
	require.NoError(t, err)
	req.Response = &http.Response{Request: origin}

	ctx, _ := fs.AddConfig(context.Background())
	_, err = NewTransport(ctx).RoundTrip(req)
	assert.ErrorIs(t, err, rest.ErrHTTPSDowngrade)
	assert.True(t, body.closed)
}

// closeRecorder is an io.ReadCloser which records whether it was closed
type closeRecorder struct {
	*strings.Reader
	closed bool
}

// Close records the close
func (c *closeRecorder) Close() error {
	c.closed = true
	return nil
}
