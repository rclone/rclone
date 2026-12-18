package drive

import (
	"context"
	"testing"

	"github.com/rclone/rclone/fs/fserrors"
	"github.com/stretchr/testify/assert"
	"google.golang.org/api/googleapi"
)

func TestShouldRetryQuotaErrors(t *testing.T) {
	for _, test := range []struct {
		name              string
		reason            string
		stopOnUploadLimit bool
		wantNoRetry       bool
		wantFatal         bool
	}{
		{name: "drive full", reason: "storageQuotaExceeded", wantNoRetry: true},
		{name: "drive full with --drive-stop-on-upload-limit", reason: "storageQuotaExceeded", stopOnUploadLimit: true, wantFatal: true},
		{name: "other quota", reason: "quotaExceeded"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := &Fs{}
			f.opt.StopOnUploadLimit = test.stopOnUploadLimit
			gerr := &googleapi.Error{Code: 403, Message: "quota exceeded",
				Errors: []googleapi.ErrorItem{{Reason: test.reason}}}
			again, err := f.shouldRetry(context.Background(), gerr)
			assert.False(t, again)
			assert.Equal(t, test.wantNoRetry, fserrors.IsNoRetryError(err), "NoRetryError")
			assert.Equal(t, test.wantFatal, fserrors.IsFatalError(err), "FatalError")
		})
	}
}
