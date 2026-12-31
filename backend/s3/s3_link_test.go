package s3

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/bucket"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newLinkTestFs(t *testing.T) *Fs {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("versions") {
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "prefix/file", r.URL.Query().Get("prefix"))
			_, err := io.WriteString(w, `<ListVersionsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
<IsTruncated>false</IsTruncated>
<Version><Key>prefix/file</Key><VersionId>version+id/1</VersionId><IsLatest>false</IsLatest>
<LastModified>2024-01-01T00:00:00Z</LastModified><Size>1</Size></Version>
</ListVersionsResult>`)
			assert.NoError(t, err)
			return
		}
		assert.Equal(t, http.MethodHead, r.Method)
		if strings.HasSuffix(r.URL.Path, "/missing") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", "1")
		w.Header().Set("Last-Modified", "Wed, 01 Jan 2025 00:00:00 GMT")
		switch {
		case r.URL.Query().Has("versionId"):
			w.Header().Set("x-amz-meta-cid", "bafkr6iversion")
		case strings.HasSuffix(r.URL.Path, "/compressed"):
			w.Header().Set("x-amz-meta-cid", "bafkr6icompressed")
			w.Header().Set("x-amz-meta-compression", "ZLIB")
		case !strings.HasSuffix(r.URL.Path, "/nocid"):
			w.Header().Set("x-amz-meta-cid", "bafkr6ifile")
		}
	}))
	t.Cleanup(server.Close)

	ctx, opt, client := SetupS3Test(t)
	opt.Endpoint = server.URL
	opt.ForcePathStyle = true
	opt.Region = "us-east-1"
	opt.AccessKeyID = "test-access-key"
	opt.SecretAccessKey = "test-secret-key"
	opt.SessionToken = "test-token+/="
	c, _, err := s3Connection(ctx, opt, client)
	require.NoError(t, err)
	f := &Fs{
		name:  "s3test",
		opt:   *opt,
		ctx:   ctx,
		c:     c,
		pacer: fs.NewPacer(ctx, pacer.NewS3(pacer.MinSleep(minSleep))),
		cache: bucket.NewCache(),
	}
	f.setRoot("bucket/prefix")
	return f
}

func linkSignature(t *testing.T, u *url.URL) string {
	t.Helper()
	q := u.Query()
	signingTime, err := time.Parse("20060102T150405Z", q.Get("X-Amz-Date"))
	require.NoError(t, err)
	q.Del("X-Amz-Signature")
	unsigned := *u
	unsigned.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, unsigned.String(), nil)
	require.NoError(t, err)
	signed, _, err := v4.NewSigner().PresignHTTP(context.Background(), aws.Credentials{
		AccessKeyID:     "test-access-key",
		SecretAccessKey: "test-secret-key",
		SessionToken:    "test-token+/=",
	}, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", signingTime, func(opt *v4.SignerOptions) {
		opt.DisableURIPathEscaping = true
	})
	require.NoError(t, err)
	result, err := url.Parse(signed)
	require.NoError(t, err)
	return result.Query().Get("X-Amz-Signature")
}

func TestCommandLink(t *testing.T) {
	f := newLinkTestFs(t)
	remote := "dir/a file +&?%\u2603.txt"
	overrides := map[string]string{
		"response-cache-control":       "private, max-age=0",
		"response-content-disposition": `attachment; filename="a +&?.txt"`,
		"response-content-encoding":    "identity",
		"response-content-language":    "en-US",
		"response-content-type":        "text/plain; charset=utf-8",
		"response-expires":             "Thu, 01 Jan 1970 00:00:00 GMT",
	}
	opts := map[string]string{"expire": "1h"}
	for k, v := range overrides {
		opts[k] = v
	}
	out, err := f.Command(context.Background(), "link", []string{remote}, opts)
	require.NoError(t, err)
	link, ok := out.(string)
	require.True(t, ok)
	u, err := url.Parse(link)
	require.NoError(t, err)
	assert.Equal(t, "/bucket/prefix/"+remote, u.Path)
	assert.NotContains(t, u.RawQuery, " ")
	q := u.Query()
	assert.Equal(t, "3600", q.Get("X-Amz-Expires"))
	assert.Equal(t, "test-token+/=", q.Get("X-Amz-Security-Token"))
	assert.Equal(t, "AWS4-HMAC-SHA256", q.Get("X-Amz-Algorithm"))
	assert.Equal(t, "host", q.Get("X-Amz-SignedHeaders"))
	for k, v := range overrides {
		assert.Equal(t, v, q.Get(k), k)
	}
	signature := q.Get("X-Amz-Signature")
	require.NotEmpty(t, signature)
	assert.Equal(t, signature, linkSignature(t, u))
	for k := range overrides {
		t.Run("Signed/"+k, func(t *testing.T) {
			tampered := *u
			changed := u.Query()
			changed.Set(k, "changed")
			tampered.RawQuery = changed.Encode()
			assert.NotEqual(t, signature, linkSignature(t, &tampered))
		})
	}
}

func TestCommandLinkExpire(t *testing.T) {
	f := newLinkTestFs(t)
	for _, test := range []struct {
		name   string
		opts   map[string]string
		expire string
	}{
		{"Default", nil, "604800"},
		{"Minimum", map[string]string{"expire": "1s"}, "1"},
		{"Maximum", map[string]string{"expire": "7d"}, "604800"},
		{"Clamped", map[string]string{"expire": "8d"}, "604800"},
		{"Off", map[string]string{"expire": "off"}, "604800"},
	} {
		t.Run(test.name, func(t *testing.T) {
			out, err := f.Command(context.Background(), "link", []string{"file"}, test.opts)
			require.NoError(t, err)
			u, err := url.Parse(out.(string))
			require.NoError(t, err)
			assert.Equal(t, test.expire, u.Query().Get("X-Amz-Expires"))
			for key := range u.Query() {
				assert.False(t, strings.HasPrefix(key, "response-"))
			}
			assert.Equal(t, u.Query().Get("X-Amz-Signature"), linkSignature(t, u))
		})
	}
}

func TestCommandLinkErrors(t *testing.T) {
	f := newLinkTestFs(t)
	for _, test := range []struct {
		name string
		args []string
		opts map[string]string
	}{
		{"NoPath", nil, nil},
		{"TooManyPaths", []string{"one", "two"}, nil},
		{"EmptyPath", []string{""}, nil},
		{"Directory", []string{"dir/"}, nil},
		{"Missing", []string{"missing"}, nil},
		{"UnknownOption", []string{"file"}, map[string]string{"response-unknown": "value"}},
		{"InvalidDate", []string{"file"}, map[string]string{"response-expires": "tomorrow"}},
		{"InvalidExpire", []string{"file"}, map[string]string{"expire": "invalid"}},
		{"EmptyExpire", []string{"file"}, map[string]string{"expire": ""}},
		{"ZeroExpire", []string{"file"}, map[string]string{"expire": "0"}},
		{"NegativeExpire", []string{"file"}, map[string]string{"expire": "-1s"}},
		{"SubsecondExpire", []string{"file"}, map[string]string{"expire": "500ms"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := f.Command(context.Background(), "link", test.args, test.opts)
			require.Error(t, err)
			assert.NotErrorIs(t, err, fs.ErrorCommandNotFound)
		})
	}
}

func TestCommandLinkVersionAt(t *testing.T) {
	f := newLinkTestFs(t)
	f.opt.VersionAt = fs.Time(time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC))
	for _, command := range []bool{false, true} {
		var link string
		if command {
			out, err := f.Command(context.Background(), "link", []string{"file"}, map[string]string{
				"response-content-type": "text/plain",
			})
			require.NoError(t, err)
			link = out.(string)
		} else {
			var err error
			link, err = f.PublicLink(context.Background(), "file", fs.DurationOff, false)
			require.NoError(t, err)
		}
		u, err := url.Parse(link)
		require.NoError(t, err)
		assert.Equal(t, "/bucket/prefix/file", u.Path)
		assert.Equal(t, "version+id/1", u.Query().Get("versionId"))
		assert.Equal(t, u.Query().Get("X-Amz-Signature"), linkSignature(t, u))
	}
}

func TestPublicLink(t *testing.T) {
	f := newLinkTestFs(t)
	link, err := f.PublicLink(context.Background(), "file", fs.DurationOff, false)
	require.NoError(t, err)
	u, err := url.Parse(link)
	require.NoError(t, err)
	assert.Equal(t, "/bucket/prefix/file", u.Path)
	assert.Equal(t, "604800", u.Query().Get("X-Amz-Expires"))
	assert.Equal(t, u.Query().Get("X-Amz-Signature"), linkSignature(t, u))
	_, err = f.PublicLink(context.Background(), "dir/", fs.DurationOff, false)
	assert.ErrorIs(t, err, fs.ErrorCantShareDirectories)
	_, err = f.PublicLink(context.Background(), "missing", fs.DurationOff, false)
	assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
}

func TestPublicLinkRequestFixups(t *testing.T) {
	for _, tt := range []struct {
		name               string
		useXID             bool
		signAcceptEncoding bool
	}{
		{"no x-id", false, true},
		{"unsigned Accept-Encoding", true, false},
		{"no x-id and unsigned Accept-Encoding", false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newLinkTestFs(t)
			f.opt.UseXID = fs.Tristate{Value: tt.useXID, Valid: true}
			f.opt.SignAcceptEncoding = fs.Tristate{Value: tt.signAcceptEncoding, Valid: true}
			c, _, err := s3Connection(f.ctx, &f.opt, getClient(f.ctx, &f.opt))
			require.NoError(t, err)
			f.c = c
			link, err := f.PublicLink(context.Background(), "file", fs.Duration(time.Hour), false)
			require.NoError(t, err)
			u, err := url.Parse(link)
			require.NoError(t, err)
			assert.Equal(t, tt.useXID, u.Query().Has("x-id"))
			assert.Equal(t, "host", u.Query().Get("X-Amz-SignedHeaders"))
			assert.Equal(t, u.Query().Get("X-Amz-Signature"), linkSignature(t, u))
		})
	}
}

func newAutonomysLinkTestFs(t *testing.T) *Fs {
	t.Helper()
	f := newLinkTestFs(t)
	f.opt.Provider = "Autonomys"
	// f.c still sends requests to the test server, so this only selects the gateway.
	f.opt.Endpoint = "https://s3.auto-drive.autonomys.xyz"
	return f
}

func TestAutonomysGateway(t *testing.T) {
	for _, endpoint := range []string{
		"https://s3.auto-drive.autonomys.xyz",
		"https://S3.Auto-Drive.Autonomys.xyz/",
		"https://s3.auto-drive.autonomys.xyz:443",
	} {
		gateway, err := autonomysGateway(endpoint)
		require.NoError(t, err, endpoint)
		assert.Equal(t, "https://gateway.autonomys.xyz", gateway, endpoint)
	}
	for _, endpoint := range []string{
		"",
		"http://127.0.0.1:9000",
		"https://s3.auto-drive.autonomys.xyz.example.com",
		"https://example.com/s3.auto-drive.autonomys.xyz",
	} {
		_, err := autonomysGateway(endpoint)
		assert.ErrorContains(t, err, "mainnet endpoint", endpoint)
	}
	_, err := autonomysGateway("https://user:secret@example.com/?token=secret")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret")
}

func TestAutonomysPublicLink(t *testing.T) {
	f := newAutonomysLinkTestFs(t)
	ctx := context.Background()
	link, err := f.PublicLink(ctx, "file", fs.DurationOff, false)
	require.NoError(t, err)
	assert.Equal(t, "https://gateway.autonomys.xyz/file/bafkr6ifile", link)
	_, err = f.PublicLink(ctx, "dir/", fs.DurationOff, false)
	assert.ErrorIs(t, err, fs.ErrorCantShareDirectories)
	_, err = f.PublicLink(ctx, "missing", fs.DurationOff, false)
	assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
	_, err = f.PublicLink(ctx, "nocid", fs.DurationOff, false)
	assert.ErrorContains(t, err, "no CID")
	_, err = f.PublicLink(ctx, "compressed", fs.DurationOff, false)
	assert.ErrorContains(t, err, `compression "ZLIB"`)
}

func TestAutonomysPublicLinkVersionAt(t *testing.T) {
	f := newAutonomysLinkTestFs(t)
	f.opt.VersionAt = fs.Time(time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC))
	link, err := f.PublicLink(context.Background(), "file", fs.DurationOff, false)
	require.NoError(t, err)
	assert.Equal(t, "https://gateway.autonomys.xyz/file/bafkr6iversion", link)
}

func TestAutonomysPublicLinkExpire(t *testing.T) {
	var buf bytes.Buffer
	fs.SetLogger(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	t.Cleanup(func() { fs.SetLogger(slog.Default().Handler()) })
	f := newAutonomysLinkTestFs(t)
	for _, test := range []struct {
		name   string
		expire fs.Duration
		quiet  bool
		notice bool
	}{
		{"Unset", fs.DurationOff, false, false},
		{"Set", fs.Duration(time.Hour), false, true},
		{"SetErrorLogLevel", fs.Duration(time.Hour), true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			buf.Reset()
			ctx := context.Background()
			if test.quiet {
				var ci *fs.ConfigInfo
				ctx, ci = fs.AddConfig(ctx)
				ci.LogLevel = fs.LogLevelError
			}
			link, err := f.PublicLink(ctx, "file", test.expire, false)
			require.NoError(t, err)
			assert.Equal(t, "https://gateway.autonomys.xyz/file/bafkr6ifile", link)
			assert.Equal(t, test.notice, strings.Contains(buf.String(), "--expire is ignored"), buf.String())
		})
	}
}

func TestAutonomysPublicLinkRefused(t *testing.T) {
	for _, test := range []struct {
		name     string
		endpoint string
		unlink   bool
		want     string
	}{
		{"Unlink", "", true, "--unlink is not supported"},
		{"Endpoint", "https://s3.example.com", false, "mainnet endpoint"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAutonomysLinkTestFs(t)
			if test.endpoint != "" {
				f.opt.Endpoint = test.endpoint
			}
			// The object is missing, so these are refused before it is read.
			link, err := f.PublicLink(context.Background(), "missing", fs.DurationOff, test.unlink)
			assert.ErrorContains(t, err, test.want)
			assert.NotErrorIs(t, err, fs.ErrorObjectNotFound)
			assert.Equal(t, "", link)
		})
	}
}

func TestAutonomysCommandLink(t *testing.T) {
	f := newAutonomysLinkTestFs(t)
	_, err := f.Command(context.Background(), "link", []string{"file"}, nil)
	assert.ErrorContains(t, err, `use "rclone link"`)
	assert.NotErrorIs(t, err, fs.ErrorCommandNotFound)
}
