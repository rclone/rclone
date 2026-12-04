// Package s3 About support: query bucket usage and quota from S3
// compatible providers that expose a usage/quota API on the same endpoint
// with the same credentials.
package s3

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4signer "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/rclone/rclone/fs"
)

// emptyPayloadSHA256 is the SHA-256 of an empty body, used as the
// payload hash when signing admin GET requests.
const emptyPayloadSHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// signAdminRequest signs req with AWS SigV4 for an admin API call,
// using the service "s3" and the given region.
//
// The admin APIs of RustFS, MinIO and Ceph all authenticate the same
// access key/secret pair as normal S3 traffic, signed as service "s3".
func signAdminRequest(ctx context.Context, creds aws.CredentialsProvider, req *http.Request, region string) error {
	v, err := creds.Retrieve(ctx)
	if err != nil {
		return fmt.Errorf("s3: about: failed to get credentials: %w", err)
	}
	if v.AccessKeyID == "" || v.SecretAccessKey == "" {
		return fmt.Errorf("s3: about: no credentials configured - set access_key_id and secret_access_key")
	}
	// Admin servers expect the empty-payload hash header, like madmin sets it.
	req.Header.Set("X-Amz-Content-Sha256", emptyPayloadSHA256)
	signer := v4signer.NewSigner()
	return signer.SignHTTP(ctx, v, req, emptyPayloadSHA256, "s3", region, time.Now())
}

// aboutStyleFromProvider maps opt.provider to an about style for about=auto.
//
// It returns an error if the provider has no known usage/quota API.
func aboutStyleFromProvider(provider string) (string, error) {
	switch provider {
	case "RustFS":
		return "rustfs", nil
	case "Minio":
		return "minio", nil
	case "Ceph":
		return "ceph", nil
	case "SeaweedFS":
		return "seaweedfs", nil
	default:
		return "", fmt.Errorf("s3: provider %q has no known usage/quota API for about=auto - set about to a specific style", provider)
	}
}

// validateAboutOpt validates opt.about: "" (disabled), "auto" (resolved
// against the provider later) or a specific style name.
//
// It returns the value verbatim ("" if disabled) so callers can
// distinguish "auto" from a resolved style.
func validateAboutOpt(about string) (string, error) {
	switch about {
	case "", "auto", "rustfs", "minio", "ceph", "seaweedfs":
		return about, nil
	default:
		return "", fmt.Errorf("s3: about %q is not one of \"auto\", \"rustfs\", \"minio\", \"ceph\", \"seaweedfs\"", about)
	}
}

// About gets the usage/quota information for the current bucket via the
// provider admin API selected by the about option.
//
// It returns an error if the about option is unset or the style has no
// data to report.
func (f *Fs) About(ctx context.Context) (*fs.Usage, error) {
	if f.opt.About == "" {
		return nil, fs.ErrorNotImplemented
	}
	return f.aboutDo(ctx, f.opt.About)
}

// aboutDo dispatches an About query to the implementation for style.
//
// An unknown style returns an error.
func (f *Fs) aboutDo(ctx context.Context, style string) (*fs.Usage, error) {
	switch style {
	case "rustfs":
		return f.aboutRustfs(ctx)
	case "minio":
		return f.aboutMinio(ctx)
	case "ceph":
		return f.aboutCeph(ctx)
	case "seaweedfs":
		return f.aboutSeaweedfs(ctx)
	default:
		return nil, fmt.Errorf("s3: about: unknown style %q", style)
	}
}

// aboutRustfs queries the RustFS admin quota-stats API.
func (f *Fs) aboutRustfs(ctx context.Context) (*fs.Usage, error) {
	return nil, fs.ErrorNotImplemented
}

// aboutMinio queries the MinIO admin datausageinfo and get-bucket-quota APIs.
func (f *Fs) aboutMinio(ctx context.Context) (*fs.Usage, error) {
	return nil, fs.ErrorNotImplemented
}

// aboutCeph queries the Ceph RGW admin ops bucket info API.
func (f *Fs) aboutCeph(ctx context.Context) (*fs.Usage, error) {
	return nil, fs.ErrorNotImplemented
}

// aboutSeaweedfs queries the SeaweedFS S3 bucket quota API.
func (f *Fs) aboutSeaweedfs(ctx context.Context) (*fs.Usage, error) {
	return nil, fs.ErrorNotImplemented
}
