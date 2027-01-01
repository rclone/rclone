// Package s3 About support: query bucket usage and quota from S3
// compatible providers that expose a usage/quota API on the same endpoint
// with the same credentials.
package s3

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4signer "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/rclone/rclone/fs"
)

// emptyPayloadSHA256 is the SHA-256 of an empty body, used as the
// payload hash when signing admin GET requests.
const emptyPayloadSHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// aboutHTTPError is a non-200 response from an admin API call.
type aboutHTTPError struct {
	url    string
	status string
	code   int
	body   string
}

// Error implements the error interface.
func (e *aboutHTTPError) Error() string {
	return fmt.Sprintf("s3: about: %s: %s: %s", e.url, e.status, e.body)
}

// HTTPStatusCode makes the status available for error classification.
func (e *aboutHTTPError) HTTPStatusCode() int {
	return e.code
}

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

// rustfsQuotaStats is the response of GET /rustfs/admin/v3/quota-stats/{bucket}.
// All fields are null when the quota is not set or usage is not yet computed.
type rustfsQuotaStats struct {
	Bucket          string   `json:"bucket"`
	QuotaLimit      *uint64  `json:"quota_limit"`
	CurrentUsage    *uint64  `json:"current_usage"`
	RemainingQuota  *uint64  `json:"remaining_quota"`
	UsagePercentage *float64 `json:"usage_percentage"`
}

// aboutURL joins the endpoint with an admin API path.
//
// A trailing slash on the endpoint is accepted by the SDK for normal
// operations but would produce double-slash admin paths, so it is trimmed.
func (f *Fs) aboutURL(path string) string {
	return strings.TrimRight(f.opt.Endpoint, "/") + path
}

// aboutRustfs queries the RustFS admin quota-stats API for the root bucket.
//
// It returns an error if the bucket is not configured or the request fails.
func (f *Fs) aboutRustfs(ctx context.Context) (*fs.Usage, error) {
	if f.rootBucket == "" {
		return nil, fmt.Errorf("s3: about: rustfs requires a bucket in the root")
	}
	region := f.opt.Region
	if region == "" {
		region = "us-east-1"
	}
	var stats rustfsQuotaStats
	err := f.aboutRequest(ctx, f.aboutURL(fmt.Sprintf("/rustfs/admin/v3/quota-stats/%s", f.rootBucket)), region, &stats)
	if err != nil {
		return nil, err
	}
	usage := &fs.Usage{}
	if stats.QuotaLimit != nil {
		usage.Total = fs.NewUsageValue(int64(*stats.QuotaLimit))
	}
	if stats.CurrentUsage != nil {
		usage.Used = fs.NewUsageValue(int64(*stats.CurrentUsage))
	}
	if stats.RemainingQuota != nil {
		usage.Free = fs.NewUsageValue(int64(*stats.RemainingQuota))
	}
	return usage, nil
}

// aboutRequest signs and sends an admin GET request and decodes the JSON
// response into out.
//
// It retries with the Fs pacer on retryable errors.
func (f *Fs) aboutRequest(ctx context.Context, url, region string, out any) error {
	return f.pacer.Call(func() (bool, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return false, err
		}
		err = signAdminRequest(ctx, f.creds, req, region)
		if err != nil {
			return false, err
		}
		resp, err := f.srv.Do(req)
		if err != nil {
			return f.shouldRetry(ctx, err)
		}
		defer fs.CheckClose(resp.Body, &err)
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
			err = &aboutHTTPError{url: req.URL.Redacted(), status: resp.Status, code: resp.StatusCode, body: string(body)}
			return f.shouldRetry(ctx, err)
		}
		err = json.NewDecoder(resp.Body).Decode(out)
		if err != nil {
			return f.shouldRetry(ctx, err)
		}
		return false, nil
	})
}

// minioBucketUsageInfo is the per-bucket entry of datausageinfo.
type minioBucketUsageInfo struct {
	Size         uint64 `json:"size"`
	ObjectsCount uint64 `json:"objectsCount"`
}

// minioDataUsageInfo is the response of GET /minio/admin/v3/datausageinfo?capacity=true.
type minioDataUsageInfo struct {
	ObjectsTotalSize uint64                          `json:"objectsTotalSize"`
	ObjectsCount     uint64                          `json:"objectsCount"`
	BucketsCount     uint64                          `json:"bucketsCount"`
	BucketsUsageInfo map[string]minioBucketUsageInfo `json:"bucketsUsageInfo"`
	Capacity         uint64                          `json:"capacity"`
	FreeCapacity     uint64                          `json:"freeCapacity"`
}

// minioBucketQuota is the response of GET /minio/admin/v3/get-bucket-quota?bucket={bucket}.
// Size 0 means no quota.
type minioBucketQuota struct {
	Quota uint64 `json:"quota"`
	Size  uint64 `json:"size"`
}

// aboutMinio queries the MinIO admin datausageinfo API and, when a bucket
// is configured, the bucket quota API.
//
// With a quota set the usage is reported against the quota; otherwise
// against the cluster capacity.
func (f *Fs) aboutMinio(ctx context.Context) (*fs.Usage, error) {
	var info minioDataUsageInfo
	// MinIO's madmin signs admin requests with an empty region.
	err := f.aboutRequest(ctx, f.aboutURL("/minio/admin/v3/datausageinfo")+"?capacity=true", "", &info)
	if err != nil {
		return nil, err
	}
	usage := &fs.Usage{}
	if f.rootBucket == "" {
		usage.Used = fs.NewUsageValue(int64(info.ObjectsTotalSize))
		usage.Objects = fs.NewUsageValue(int64(info.ObjectsCount))
		if info.Capacity > 0 {
			usage.Total = fs.NewUsageValue(int64(info.Capacity))
		}
		if info.FreeCapacity > 0 {
			usage.Free = fs.NewUsageValue(int64(info.FreeCapacity))
		}
		return usage, nil
	}
	bucketUsage, bucketKnown := info.BucketsUsageInfo[f.rootBucket]
	if !bucketKnown {
		// A bucket the usage scanner has not reported yet (e.g. freshly
		// created): its usage is unknown, not zero.
		fs.Debugf(f, "s3: about: minio: bucket %q missing from datausageinfo", f.rootBucket)
	} else {
		usage.Used = fs.NewUsageValue(int64(bucketUsage.Size))
		usage.Objects = fs.NewUsageValue(int64(bucketUsage.ObjectsCount))
	}
	var quota minioBucketQuota
	err = f.aboutRequest(ctx, f.aboutURL("/minio/admin/v3/get-bucket-quota")+"?bucket="+url.QueryEscape(f.rootBucket), "", &quota)
	if err != nil {
		if !isIgnorableAboutError(err) {
			return nil, err
		}
		// No permission to read the quota: report cluster numbers instead.
		fs.Debugf(f, "s3: about: minio: bucket quota unavailable: %v", err)
	}
	// Older MinIO reports the quota in the deprecated quota field only.
	quotaSize := quota.Size
	if quotaSize == 0 {
		quotaSize = quota.Quota
	}
	if quotaSize > 0 {
		usage.Total = fs.NewUsageValue(int64(quotaSize))
		if bucketKnown {
			if free := int64(quotaSize) - int64(bucketUsage.Size); free > 0 {
				usage.Free = fs.NewUsageValue(free)
			}
		}
	} else {
		if info.Capacity > 0 {
			usage.Total = fs.NewUsageValue(int64(info.Capacity))
		}
		if info.FreeCapacity > 0 {
			usage.Free = fs.NewUsageValue(int64(info.FreeCapacity))
		}
	}
	return usage, nil
}

// isIgnorableAboutError reports whether err is an About failure that
// only degrades the result (missing permission or missing endpoint)
// rather than making the whole query fail.
func isIgnorableAboutError(err error) bool {
	var httpErr interface{ HTTPStatusCode() int }
	if errors.As(err, &httpErr) {
		code := httpErr.HTTPStatusCode()
		return code == http.StatusForbidden || code == http.StatusNotFound
	}
	return false
}

// cephRgwUsage is the usage entry of a Ceph RGW bucket info response.
type cephRgwUsage struct {
	Size       uint64  `json:"size"`
	NumObjects *uint64 `json:"num_objects"`
}

// cephQuotaSpec is the bucket_quota field of a Ceph RGW bucket info response.
// max_size < 0 or enabled false means no quota.
type cephQuotaSpec struct {
	Enabled *bool  `json:"enabled"`
	MaxSize *int64 `json:"max_size"`
}

// cephBucketInfo is the response of GET /admin/bucket?bucket={bucket}&stats=true.
type cephBucketInfo struct {
	Usage       map[string]cephRgwUsage `json:"usage"`
	BucketQuota cephQuotaSpec           `json:"bucket_quota"`
}

// aboutCeph queries the Ceph RGW admin ops API for bucket stats and quota.
//
// It requires a bucket in the root and a user with buckets=read caps.
func (f *Fs) aboutCeph(ctx context.Context) (*fs.Usage, error) {
	if f.rootBucket == "" {
		return nil, fmt.Errorf("s3: about: ceph requires a bucket in the root")
	}
	v := url.Values{}
	v.Set("bucket", f.rootBucket)
	v.Set("stats", "true")
	v.Set("format", "json")
	// go-ceph signs the admin ops API with region "default".
	var info cephBucketInfo
	err := f.aboutRequest(ctx, f.aboutURL("/admin/bucket")+"?"+v.Encode(), "default", &info)
	if err != nil {
		return nil, err
	}
	usage := &fs.Usage{}
	if rgwMain, ok := info.Usage["rgw.main"]; ok {
		usage.Used = fs.NewUsageValue(int64(rgwMain.Size))
		if rgwMain.NumObjects != nil {
			usage.Objects = fs.NewUsageValue(int64(*rgwMain.NumObjects))
		}
	}
	if info.BucketQuota.Enabled != nil && *info.BucketQuota.Enabled &&
		info.BucketQuota.MaxSize != nil && *info.BucketQuota.MaxSize > 0 {
		usage.Total = fs.NewUsageValue(*info.BucketQuota.MaxSize)
		if usage.Used != nil {
			if free := *info.BucketQuota.MaxSize - *usage.Used; free > 0 {
				usage.Free = fs.NewUsageValue(free)
			}
		}
	}
	return usage, nil
}

// seaweedfsQuota is the response of GET /{bucket}?seaweedfs-quota.
// The GET always reports quota_unit "B" (absolute bytes) and quota_size
// 0 when no quota is set.
type seaweedfsQuota struct {
	QuotaSize    int64  `json:"quota_size"`
	QuotaUnit    string `json:"quota_unit"`
	QuotaEnabled bool   `json:"quota_enabled"`
}

// aboutSeaweedfs queries the SeaweedFS S3 bucket quota API.
//
// SeaweedFS does not expose bucket usage over HTTP, so only the quota
// (Total) is reported when enabled.
func (f *Fs) aboutSeaweedfs(ctx context.Context) (*fs.Usage, error) {
	if f.rootBucket == "" {
		return nil, fmt.Errorf("s3: about: seaweedfs requires a bucket in the root")
	}
	region := f.opt.Region
	if region == "" {
		region = "us-east-1"
	}
	var quota seaweedfsQuota
	err := f.aboutRequest(ctx, f.aboutURL("/"+f.rootBucket)+"?seaweedfs-quota", region, &quota)
	if err != nil {
		return nil, err
	}
	usage := &fs.Usage{}
	if quota.QuotaEnabled && quota.QuotaSize > 0 {
		if quota.QuotaUnit != "" && quota.QuotaUnit != "B" {
			return nil, fmt.Errorf("s3: about: seaweedfs: unexpected quota_unit %q", quota.QuotaUnit)
		}
		usage.Total = fs.NewUsageValue(quota.QuotaSize)
	}
	return usage, nil
}
