package onedrive

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/lib/env"
	"github.com/rclone/rclone/lib/rest"
)

// certificateTransport shares the SDK's in-memory token cache across resources.
type certificateTransport struct {
	base      http.RoundTripper
	cred      azcore.TokenCredential
	graphHost string
}

// Treat incomplete TPM settings as certificate errors before considering user OAuth.
func (opt *Options) useClientCertificate() bool {
	return opt.ClientCertificatePath != "" || opt.ClientCertificateKey != "" || opt.ClientCertificateTPM || opt.TPMKeyHandle != ""
}

// certificateBaseClient keeps assertions, token responses and pre-authenticated
// URLs out of HTTP dumps, including --dump curl and --dump errors.
func certificateBaseClient(ctx context.Context) *http.Client {
	ctx, ci := fs.AddConfig(ctx)
	ci.Dump = 0
	return fshttp.NewClient(ctx)
}

func newCertificateClient(base *http.Client, m configmap.Getter, opt *Options) (*http.Client, error) {
	clientID, _ := m.Get(config.ConfigClientID)
	secret, _ := m.Get(config.ConfigClientSecret)
	switch {
	case !opt.ClientCredentials:
		return nil, errors.New("client_certificate_path requires client_credentials = true")
	case opt.ClientCertificatePath == "":
		return nil, errors.New("platform signing requires client_certificate_path")
	case opt.ClientCertificateKey != "" && (opt.ClientCertificateTPM || opt.TPMKeyHandle != ""):
		return nil, errors.New("client_certificate_key cannot be combined with client_certificate_tpm or client_certificate_tpm_handle")
	case !opt.ClientCertificateTPM && opt.TPMKeyHandle != "":
		return nil, errors.New("client_certificate_tpm_handle requires client_certificate_tpm = true")
	case strings.TrimSpace(opt.Tenant) == "":
		return nil, errors.New("client_certificate_path requires tenant")
	case strings.TrimSpace(clientID) == "":
		return nil, errors.New("client_certificate_path requires client_id")
	case secret != "":
		return nil, errors.New("client_secret and client_certificate_path are mutually exclusive")
	case opt.TenantURL != "":
		return nil, errors.New("tenant_url cannot be used with client_certificate_path")
	case authEndpoint[opt.Region] == "" || graphAPIEndpoint[opt.Region] == "":
		return nil, fmt.Errorf("unknown OneDrive region %q", opt.Region)
	}

	data, err := os.ReadFile(env.ShellExpand(opt.ClientCertificatePath))
	if err != nil {
		return nil, fmt.Errorf("failed to read client certificate: %w", err)
	}
	var options azcore.ClientOptions
	options.Cloud.ActiveDirectoryAuthorityHost = authEndpoint[opt.Region]
	// Never replay a signed assertion on a redirect.
	options.Transport = rest.ClientWithNoRedirects(base)
	var cred azcore.TokenCredential
	if opt.ClientCertificateKey != "" || opt.ClientCertificateTPM {
		cred, err = newPlatformCredential(data, opt, clientID, options)
	} else {
		certs, key, parseErr := azidentity.ParseCertificates(data, nil)
		if parseErr != nil {
			return nil, fmt.Errorf("failed to parse client certificate: %w", parseErr)
		}
		cred, err = azidentity.NewClientCertificateCredential(opt.Tenant, clientID, certs, key,
			&azidentity.ClientCertificateCredentialOptions{ClientOptions: options})
	}
	if err != nil {
		return nil, fmt.Errorf("invalid client certificate credentials: %w", err)
	}
	client := *base
	client.Transport = &certificateTransport{
		base:      base.Transport,
		cred:      cred,
		graphHost: strings.TrimPrefix(graphAPIEndpoint[opt.Region], "https://"),
	}
	return &client, nil
}

// RoundTrip selects the audience on every hop, including redirects and next links.
func (t *certificateTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	auth := urlAuthForHost(req.URL, t.graphHost)
	if auth == urlAuthNone || req.URL.Query().Has("access_token") {
		return t.base.RoundTrip(req)
	}
	scope := "https://" + strings.ToLower(req.URL.Host) + "/.default"
	token, err := t.cred.GetToken(req.Context(), policy.TokenRequestOptions{Scopes: []string{scope}})
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		// The SDK's error text can include the entire token endpoint response.
		var failed *azidentity.AuthenticationFailedError
		switch {
		case req.Context().Err() != nil:
			return nil, req.Context().Err()
		case errors.As(err, &failed) && failed.RawResponse != nil:
			err = fmt.Errorf("Entra ID returned HTTP %d", failed.RawResponse.StatusCode)
		default:
			if _, ok := t.cred.(*azidentity.ClientAssertionCredential); ok {
				err = errors.New("Entra ID token request failed, check connectivity, signing key access and PS256 support")
			} else {
				err = errors.New("Entra ID token request failed, check connectivity and application credentials")
			}
		}
		if auth == urlAuthSharePoint {
			return nil, fmt.Errorf("%w: failed to get a SharePoint token: %w", errPreauthRetired, err)
		}
		return nil, fmt.Errorf("failed to get a Graph token with client certificate: %w", err)
	}
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+token.Token)
	return t.base.RoundTrip(req)
}
