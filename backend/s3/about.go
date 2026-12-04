// Package s3 About support: query bucket usage and quota from S3
// compatible providers that expose a usage/quota API on the same endpoint
// with the same credentials.
package s3

import (
	"fmt"
)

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
