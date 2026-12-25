package onedrive

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/fshttp"
	fsync "github.com/rclone/rclone/fs/sync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func certificateConfig(path string) configmap.Simple {
	return configmap.Simple{
		"region": "global", "tenant": "11111111-1111-1111-1111-111111111111",
		"client_id": "22222222-2222-2222-2222-222222222222", "client_credentials": "true",
		"client_certificate_path": path, "drive_id": "library", "drive_type": driveTypeSharepoint,
		"chunk_size": "10Mi", "upload_cutoff": "off", "list_chunk": "1000",
	}
}

func testCertificate(t *testing.T, mismatch bool) (string, *rsa.PublicKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if mismatch {
		key, err = rsa.GenerateKey(rand.Reader, 2048)
		require.NoError(t, err)
	}
	data = append(data, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})...)
	path := filepath.Join(t.TempDir(), "client.pem")
	require.NoError(t, os.WriteFile(path, data, 0600))
	return path, &key.PublicKey
}

// certificateTestConfig routes all HTTPS requests, including SDK discovery,
// through a local server. The access token identifies its intended host.
func certificateTestConfig(t *testing.T, region string, handler http.HandlerFunc, token func(http.ResponseWriter, string)) (context.Context, configmap.Simple) {
	t.Helper()
	t.Setenv("AZURE_REGIONAL_AUTHORITY_NAME", "")
	t.Setenv("MSAL_FORCE_REGION", "")
	path, publicKey := testCertificate(t, false)
	m := certificateConfig(path)
	m["region"] = region
	tenant, clientID := m["tenant"], m["client_id"]
	authority := authEndpoint[region]
	host := strings.TrimPrefix(authority, "https://")
	base := authority + "/" + tenant
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/common/discovery/instance":
			_, _ = fmt.Fprintf(w, `{"tenant_discovery_endpoint":"%s/v2.0/.well-known/openid-configuration",
				"metadata":[{"preferred_network":%q,"preferred_cache":%q,"aliases":[%q]}]}`, base, host, host, host)
		case "/" + tenant + "/v2.0/.well-known/openid-configuration":
			assert.Equal(t, host, r.Host)
			_, _ = fmt.Fprintf(w, `{"issuer":"%s/v2.0","authorization_endpoint":%q,"token_endpoint":%q}`, base, base+authPath, base+tokenPath)
		case "/" + tenant + tokenPath:
			assert.Equal(t, host, r.Host)
			assert.Equal(t, http.MethodPost, r.Method)
			assert.NoError(t, r.ParseForm())
			assert.Equal(t, "client_credentials", r.PostForm.Get("grant_type"))
			assert.Equal(t, clientID, r.PostForm.Get("client_id"))
			assert.False(t, r.PostForm.Has("client_secret"))
			assert.Empty(t, r.Header.Get("Authorization"))
			assert.Equal(t, "urn:ietf:params:oauth:client-assertion-type:jwt-bearer", r.PostForm.Get("client_assertion_type"))
			_, err := jwt.Parse(r.PostForm.Get("client_assertion"), func(*jwt.Token) (any, error) {
				return publicKey, nil
			}, jwt.WithValidMethods([]string{"PS256"}), jwt.WithIssuer(clientID), jwt.WithSubject(clientID), jwt.WithAudience(base+tokenPath), jwt.WithExpirationRequired())
			assert.NoError(t, err)
			scopes := slices.DeleteFunc(strings.Fields(r.PostForm.Get("scope")), func(s string) bool {
				return s == "openid" || s == "offline_access" || s == "profile"
			})
			if !assert.Len(t, scopes, 1) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			resource := strings.TrimSuffix(strings.TrimPrefix(scopes[0], "https://"), "/.default")
			assert.Equal(t, "https://"+resource+"/.default", scopes[0])
			if token != nil {
				token(w, resource)
				return
			}
			_, _ = fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600,"token_type":"Bearer"}`, resource)
		default:
			handler(w, r)
		}
	}))
	t.Cleanup(server.Close)
	ctx, ci := fs.AddConfig(t.Context())
	ci.UserAgent = "rclone-test-" + server.Listener.Addr().String()
	ci.DisableHTTP2 = true
	ci.Dump = 0
	fshttp.NewTransport(ctx).RegisterProtocol("https", redirectTransport{server})
	return ctx, m
}

func TestCertificateConfig(t *testing.T) {
	ctx, m := certificateTestConfig(t, regionUS, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "graph.microsoft.us", r.Host)
		assert.Equal(t, "/v1.0/drives/library/root", r.URL.Path)
		assert.Equal(t, "Bearer graph.microsoft.us", r.Header.Get("Authorization"))
		_, _ = fmt.Fprint(w, `{"id":"root","parentReference":{"driveType":"documentLibrary"}}`)
	}, nil)
	delete(m, "drive_type")
	out, err := Config(ctx, "test", m, fs.ConfigIn{})
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, "driveid_final_end", out.State)
	assert.Equal(t, driveTypeSharepoint, m["drive_type"])
	assert.NotContains(t, m, "token")
	delete(m, "drive_id")
	out, err = Config(ctx, "test", m, fs.ConfigIn{})
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, "driveid_end", out.State)
	_, err = Config(ctx, "test", m, fs.ConfigIn{State: out.State})
	require.ErrorContains(t, err, "drive_id")
	out, err = Config(ctx, "test", m, fs.ConfigIn{State: out.State, Result: "library"})
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, "driveid_final_end", out.State)
	assert.Equal(t, "library", m["drive_id"])
}

func TestCertificateRootWithoutParent(t *testing.T) {
	ctx, m := certificateTestConfig(t, regionGlobal, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"id":"root"}`)
	}, nil)
	out, err := Config(ctx, "test", m, fs.ConfigIn{})
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, "driveid_final_end", out.State)
	assert.Equal(t, driveTypeSharepoint, m["drive_type"])
	delete(m, "drive_type")
	_, err = Config(ctx, "test", m, fs.ConfigIn{})
	assert.ErrorContains(t, err, "drive_type")
}

func TestCertificateConfigErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "invalid.pem")
	require.NoError(t, os.WriteFile(path, []byte("invalid"), 0600))
	mismatch, _ := testCertificate(t, true)
	for _, tc := range []struct{ option, value, want string }{
		{"client_id", "", "client_id"},
		{"tenant", "", "tenant"},
		{"client_credentials", "false", "client_credentials"},
		{"client_secret", "conflict", "client_secret"},
		{"region", "unknown", "region"},
		{"tenant_url", "https://example.org", "tenant_url"},
		{"client_certificate_path", mismatch, "match"},
		{"client_certificate_path", path, "parse client certificate"},
		{"client_certificate_path", path + ".missing", "read client certificate"},
	} {
		t.Run(tc.option, func(t *testing.T) {
			m := certificateConfig(path)
			m[tc.option] = tc.value
			m["root_folder_id"] = "root"
			m["token"] = `{"access_token":"stored","expiry":"2099-01-01T00:00:00Z"}`
			_, err := Config(t.Context(), "test", m, fs.ConfigIn{})
			assert.ErrorContains(t, err, tc.want)
			f, err := NewFs(t.Context(), "test", "", m)
			if f != nil {
				require.NoError(t, f.(*Fs).Shutdown(t.Context()))
			}
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func TestCertificateTPMConfigErrors(t *testing.T) {
	path, _ := testCertificate(t, false)
	for _, tc := range []struct{ option, value, want string }{
		{"client_certificate_path", "", "client_certificate_path"},
		{"client_certificate_tpm", "false", "client_certificate_tpm"},
		{"client_certificate_tpm_handle", "", "client_certificate_tpm_handle"},
		{"client_certificate_tpm_handle", "0x40000001", "persistent"},
		{"client_certificate_tpm_handle", "0x181000001", "persistent"},
		{"client_certificate_tpm_handle", "invalid", "persistent"},
		{"client_secret", "forbidden", "client_secret"},
		{"client_credentials", "false", "client_credentials"},
		{"client_certificate_path", path, "public certificate"},
	} {
		t.Run(tc.option, func(t *testing.T) {
			m := certificateConfig(path)
			m["client_certificate_tpm"] = "true"
			m["client_certificate_tpm_handle"] = "0x81000001"
			m[tc.option] = tc.value
			m["root_folder_id"] = "root"
			m["token"] = `{"access_token":"stored","expiry":"2099-01-01T00:00:00Z"}`
			_, err := Config(t.Context(), "test", m, fs.ConfigIn{})
			assert.ErrorContains(t, err, tc.want)
			f, err := NewFs(t.Context(), "test", "", m)
			if f != nil {
				require.NoError(t, f.(*Fs).Shutdown(t.Context()))
			}
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func TestCertificateKeyConfigErrors(t *testing.T) {
	path, _ := testCertificate(t, false)
	for _, tc := range []struct{ option, value, want string }{
		{"client_certificate_path", "", "client_certificate_path"},
		{"client_certificate_key", "windows-tpm:service:example", "scope"},
		{"client_certificate_key", "windows-tpm:user:", "name"},
		{"client_certificate_key", "macos-keychain: ", "label"},
		{"client_certificate_key", "linux-tpm:0x40000001", "persistent"},
		{"client_certificate_key", "unknown:example", "client_certificate_key"},
		{"client_certificate_tpm", "true", "client_certificate_key"},
		{"client_certificate_tpm_handle", "0x81000001", "client_certificate_key"},
		{"client_secret", "conflict", "client_secret"},
		{"client_credentials", "false", "client_credentials"},
		{"client_certificate_path", path, "public certificate"},
	} {
		t.Run(tc.option, func(t *testing.T) {
			m := certificateConfig(path)
			m["client_certificate_key"] = "macos-keychain:example"
			m[tc.option] = tc.value
			m["root_folder_id"] = "root"
			m["token"] = `{"access_token":"stored","expiry":"2099-01-01T00:00:00Z"}`
			_, err := Config(t.Context(), "test", m, fs.ConfigIn{})
			assert.ErrorContains(t, err, tc.want)
			f, err := NewFs(t.Context(), "test", "", m)
			if f != nil {
				require.NoError(t, f.(*Fs).Shutdown(t.Context()))
			}
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func TestCertificateCopy(t *testing.T) {
	const drive = "/v1.0/drives/library"
	var downloads atomic.Int32
	var nested atomic.Value
	nested.Store("first")
	ctx, m := certificateTestConfig(t, regionGlobal, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		if r.URL.Path == "/download.aspx" {
			assert.Equal(t, "Bearer contoso.sharepoint.com", r.Header.Get("Authorization"))
			_, _ = fmt.Fprint(w, nested.Load())
			return
		}
		assert.Equal(t, "Bearer graph.microsoft.com", r.Header.Get("Authorization"))
		switch r.URL.Path {
		case drive + "/root":
			_, _ = fmt.Fprint(w, `{"id":"root","folder":{}}`)
		case drive + "/items/root/children":
			_, _ = fmt.Fprint(w, `{"value":[
				{"id":"a","name":"a.txt","file":{},"size":4,"lastModifiedDateTime":"2025-01-01T00:00:00Z"},
				{"id":"dir","name":"sub","folder":{"childCount":1}}]}`)
		case drive + "/items/dir/children":
			_, _ = fmt.Fprintf(w, `{"value":[
				{"id":"b","name":"b.txt","file":{},"size":%d,"lastModifiedDateTime":"2025-01-01T00:00:00Z"}]}`, len(nested.Load().(string)))
		case drive + "/items/a/content":
			downloads.Add(1)
			_, _ = fmt.Fprint(w, "root")
		case drive + "/items/b/content":
			downloads.Add(1)
			http.Redirect(w, r, "https://contoso.sharepoint.com/download.aspx", http.StatusFound)
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}, nil)
	src, err := NewFs(ctx, "spcert", "", m)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, src.(*Fs).Shutdown(ctx)) })
	target := t.TempDir()
	dst, err := fs.NewFs(ctx, target)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(target, "local.txt"), []byte("keep"), 0600))

	checkCopy := func(wantDownloads int32) {
		t.Helper()
		require.NoError(t, fsync.CopyDir(ctx, dst, src, false))
		assert.Equal(t, wantDownloads, downloads.Swap(0))
		for path, want := range map[string]string{"a.txt": "root", "sub/b.txt": nested.Load().(string), "local.txt": "keep"} {
			got, err := os.ReadFile(filepath.Join(target, path))
			require.NoError(t, err)
			assert.Equal(t, want, string(got), path)
		}
	}
	checkCopy(2)
	checkCopy(0)
	nested.Store("updated")
	checkCopy(1)
}

func TestCertificateTokens(t *testing.T) {
	const (
		graph = "graph.microsoft.com"
		site  = "contoso.sharepoint.com"
		other = "other.sharepoint.com"
	)
	var graphTokens, siteTokens atomic.Int32
	ctx, m := certificateTestConfig(t, regionGlobal, func(w http.ResponseWriter, r *http.Request) {
		want := "Bearer " + r.Host
		switch r.URL.Path {
		case "/v1.0/drives/library/root":
			want = "Bearer initial"
			_, _ = fmt.Fprint(w, `{"id":"root"}`)
		case "/redirect":
			http.Redirect(w, r, "https://"+other+"/next", http.StatusFound)
		case "/next":
			want = "Bearer " + other
			http.Redirect(w, r, "https://"+other+"/anonymous?tempauth=opaque", http.StatusFound)
		case "/anonymous":
			want = ""
		case "/data":
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		assert.Equal(t, want, r.Header.Get("Authorization"))
	}, func(w http.ResponseWriter, resource string) {
		switch resource {
		case graph:
			if graphTokens.Add(1) == 1 {
				// Within the SDK's early refresh window.
				_, _ = fmt.Fprint(w, `{"access_token":"initial","expires_in":1,"token_type":"Bearer"}`)
				return
			}
		case site:
			siteTokens.Add(1)
		case other:
		default:
			t.Errorf("unexpected token audience %s", resource)
		}
		_, _ = fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600,"token_type":"Bearer"}`, resource)
	})
	m["token"] = `{"access_token":"stored","expiry":"2099-01-01T00:00:00Z"}`
	before := maps.Clone(m)
	src, err := NewFs(ctx, "test", "", m)
	require.NoError(t, err)
	f := src.(*Fs)
	assert.Nil(t, f.tokenRenewer)

	get := func(rawURL string) {
		client, err := f.clientForURL(ctx, rawURL)
		if !assert.NoError(t, err) {
			return
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if !assert.NoError(t, err) {
			return
		}
		resp, err := client.Do(req)
		if assert.NoError(t, err) {
			assert.NoError(t, resp.Body.Close())
		}
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { get("https://" + graph + "/data") })
		wg.Go(func() { get("https://" + site + "/data") })
	}
	wg.Wait()
	get("https://" + site + "/redirect")
	get("https://" + graph + "/anonymous?tempauth=opaque")
	get("https://" + site + "/anonymous?access_token=opaque")
	get("https://" + site + ".example.org/anonymous")
	assert.Equal(t, int32(2), graphTokens.Load())
	assert.Equal(t, int32(1), siteTokens.Load())
	assert.Equal(t, before, m)
	assert.NoError(t, f.Shutdown(ctx))
	assert.NoError(t, f.Shutdown(ctx))
}

func TestCertificateRejected(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body, want string
	}{
		{"rejected", http.StatusBadRequest, `{"error":"invalid_client","error_description":"sensitive details"}`, "HTTP 400"},
		{"malformed", http.StatusOK, `{"access_token":"sensitive details"`, "token request failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, m := certificateTestConfig(t, regionGlobal, func(w http.ResponseWriter, r *http.Request) {
				t.Error("unexpected fallback after authentication failure")
				w.WriteHeader(http.StatusForbidden)
			}, func(w http.ResponseWriter, resource string) {
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, tc.body)
			})
			m["token"] = `{"access_token":"stored","expiry":"2099-01-01T00:00:00Z"}`
			_, err := NewFs(ctx, "test", "", m)
			require.ErrorContains(t, err, tc.want)
			assert.NotContains(t, err.Error(), "sensitive details")
		})
	}
}
