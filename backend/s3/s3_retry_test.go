package s3

import (
	"context"
	"net"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSDKRetryExhaustion(t *testing.T) {
	// A closed real listener produces a connection failure through the native
	// HTTP transport and SDK retryer, without substituting either component.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	endpoint := "http://" + listener.Addr().String()
	require.NoError(t, listener.Close())
	ctx, ci := fs.AddConfig(context.Background())
	ci.LowLevelRetries = 2
	remote, err := fs.NewFs(ctx, ":s3,provider=Other,endpoint='"+endpoint+"',force_path_style,env_auth=false:")
	require.NoError(t, err)
	f := remote.(*Fs)
	request := &awss3.GetObjectInput{Bucket: aws.String("bucket"), Key: aws.String("file")}
	calls := 0
	err = f.pacer.Call(func() (bool, error) {
		calls++
		_, requestErr := f.c.GetObject(ctx, request)
		return f.shouldRetry(ctx, requestErr)
	})
	var exhausted *retry.MaxAttemptsError
	require.ErrorAs(t, err, &exhausted)
	assert.Equal(t, ci.LowLevelRetries, exhausted.Attempt)
	assert.Equal(t, 1, calls, "the SDK already spent the low-level retry budget")
	assert.True(t, fserrors.IsRetryError(err), "the operation must retain its retryable failure")
}
