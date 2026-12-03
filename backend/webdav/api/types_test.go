package api

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/rclone/rclone/fs/fserrors"
)

func TestPropStatusOK(t *testing.T) {
	tests := []struct {
		name   string
		status []string
		want   bool
	}{
		{"Empty status", []string{}, true},
		{"Single 200 OK", []string{"HTTP/1.1 200 OK"}, true},
		{"Single 404 Not Found", []string{"HTTP/1.1 404 Not Found"}, false},
		{"Mixed status with 404 first", []string{"HTTP/1.1 404 Not Found", "HTTP/1.1 200 OK"}, true},
		{"Mixed status with 200 first", []string{"HTTP/1.1 200 OK", "HTTP/1.1 404 Not Found"}, true},
		{"Multiple non-2xx statuses", []string{"HTTP/1.1 404 Not Found", "HTTP/1.1 403 Forbidden"}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Prop{Status: tt.status}
			if got := p.StatusOK(); got != tt.want {
				t.Errorf("Prop.StatusOK() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestErrorTemporary checks an Error reports the HTTP statuses which
// are worth retrying as temporary so fserrors.ShouldRetry can see it
// without needing the original http.Response.
func TestErrorTemporary(t *testing.T) {
	tests := []struct {
		name string
		code int
		want bool
	}{
		{"423 Locked", http.StatusLocked, true},
		{"425 Too Early", http.StatusTooEarly, true},
		{"429 Too Many Requests", http.StatusTooManyRequests, true},
		{"500 Internal Server Error", http.StatusInternalServerError, true},
		{"502 Bad Gateway", http.StatusBadGateway, true},
		{"503 Service Unavailable", http.StatusServiceUnavailable, true},
		{"504 Gateway Timeout", http.StatusGatewayTimeout, true},
		{"509 Bandwidth Limit Exceeded", 509, true},
		{"400 Bad Request", http.StatusBadRequest, false},
		{"401 Unauthorized", http.StatusUnauthorized, false},
		{"404 Not Found", http.StatusNotFound, false},
		{"409 Conflict", http.StatusConflict, false},
		{"501 Not Implemented", http.StatusNotImplemented, false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := &Error{StatusCode: test.code}
			if got := err.Temporary(); got != test.want {
				t.Errorf("Error.Temporary() = %v, want %v", got, test.want)
			}
			if got := fserrors.ShouldRetry(err); got != test.want {
				t.Errorf("fserrors.ShouldRetry() = %v, want %v", got, test.want)
			}
		})
	}
}

// TestErrorTemporaryWrapped checks a retryable Error is still recognised
// after rclone wraps it on the way out of the backend.
func TestErrorTemporaryWrapped(t *testing.T) {
	err := fmt.Errorf("couldn't list files: %w", &Error{StatusCode: http.StatusServiceUnavailable})
	if !fserrors.ShouldRetry(err) {
		t.Errorf("fserrors.ShouldRetry(%v) = false, want true", err)
	}
}
