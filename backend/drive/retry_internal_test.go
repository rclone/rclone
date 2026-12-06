package drive

import (
	"context"
	"testing"

	"github.com/rclone/rclone/fs/fserrors"
	"github.com/stretchr/testify/assert"
	"google.golang.org/api/googleapi"
)

func TestShouldRetryStorageQuotaExceeded(t *testing.T) {
	f := &Fs{}
	gerr := &googleapi.Error{Code: 403, Message: "The user's Drive storage quota has been exceeded.",
		Errors: []googleapi.ErrorItem{{Reason: "storageQuotaExceeded"}}}
	again, err := f.shouldRetry(context.Background(), gerr)
	assert.False(t, again)
	assert.True(t, fserrors.IsNoRetryError(err), "a full drive must not trigger a whole-sync retry")
}
