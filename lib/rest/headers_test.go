package rest

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseSizeFromHeaders(t *testing.T) {
	testCases := []struct {
		ContentLength, ContentRange string
		Size                        int64
	}{{
		"", "", -1,
	}, {
		"42", "", 42,
	}, {
		"0", "", 0,
	}, {
		"-5", "", -1,
	}, {
		"-5", "bytes 0-1/42", -1,
	}, {
		"42", "invalid", -1,
	}, {
		"", "bytes 22-33/42", 42,
	}, {
		"12", "bytes 22-33/42", 42,
	}, {
		"12", "otherUnit 22-33/42", -1,
	}, {
		"12", "bytes 22-33/*", -1,
	}, {
		"", "bytes 0-1/-5", -1,
	}, {
		"2", "bytes 0-1/-5", -1,
	}, {
		"", "bytes */0", 0,
	}, {
		"0", "bytes */42", 42,
	}, {
		"", "bytes 0-1/+42", -1,
	}}
	for _, testCase := range testCases {
		headers := make(http.Header, 2)
		if len(testCase.ContentLength) > 0 {
			headers.Set("Content-Length", testCase.ContentLength)
		}
		if len(testCase.ContentRange) > 0 {
			headers.Set("Content-Range", testCase.ContentRange)
		}
		assert.Equalf(t, testCase.Size, ParseSizeFromHeaders(headers), "%+v", testCase)
	}
}

func TestParseContentRange(t *testing.T) {
	for _, test := range []struct {
		in      string
		want    ContentRange
		wantErr bool
	}{
		{in: "bytes 2-4/10", want: ContentRange{Start: 2, End: 4, Size: 10}},
		{in: "bytes 2-4/*", want: ContentRange{Start: 2, End: 4, Size: -1}},
		{in: "bytes 0-0/1", want: ContentRange{Start: 0, End: 0, Size: 1}},
		{in: "bytes +2-4/10", wantErr: true},
		{in: "bytes 2-+4/10", wantErr: true},
		{in: "bytes 2-4/+10", wantErr: true},
		{in: "bytes 2-4/-10", wantErr: true},
		{in: "bytes -2-4/10", wantErr: true},
		{in: "bytes 2-/10", wantErr: true},
		{in: "bytes 4-2/10", wantErr: true},
		{in: "bytes 2-10/10", wantErr: true},
		{in: "bytes */10", wantErr: true},
		{in: "bytes 0x40-4/10", wantErr: true},
		{in: "bytes 2-0x4/10", wantErr: true},
		{in: "bytes 2-4/0x10", wantErr: true},
		{in: "bytes 2a-4/10", wantErr: true},
		{in: "bytes 2-4/1_0", wantErr: true},
		{in: "bytes  2-4/10", wantErr: true},
	} {
		got, err := ParseContentRange(test.in)
		if test.wantErr {
			assert.Error(t, err, test.in)
			continue
		}
		assert.NoError(t, err, test.in)
		assert.Equal(t, test.want, got, test.in)
	}
}

func TestCheckContentRange(t *testing.T) {
	testCases := []struct {
		name          string
		status        int
		contentRange  string
		contentLength int64
		unknownSize   bool
		options       []fs.OpenOption
		wantErr       bool
		wantErrorIs   error
	}{
		{
			name:          "exact range",
			status:        http.StatusPartialContent,
			contentRange:  "bytes 2-4/10",
			contentLength: 3,
			options:       []fs.OpenOption{&fs.RangeOption{Start: 2, End: 4}},
		},
		{
			name:          "unknown content length",
			status:        http.StatusPartialContent,
			contentRange:  "bytes 2-4/10",
			contentLength: -1,
			options:       []fs.OpenOption{&fs.RangeOption{Start: 2, End: 4}},
		},
		{
			name:          "unknown complete length",
			status:        http.StatusPartialContent,
			contentRange:  "bytes 2-4/*",
			contentLength: 3,
			options:       []fs.OpenOption{&fs.RangeOption{Start: 2, End: 4}},
		},
		{
			name:          "open ended range",
			status:        http.StatusPartialContent,
			contentRange:  "bytes 2-9/10",
			contentLength: 8,
			options:       []fs.OpenOption{&fs.RangeOption{Start: 2, End: -1}},
		},
		{
			name:          "suffix range",
			status:        http.StatusPartialContent,
			contentRange:  "bytes 6-9/10",
			contentLength: 4,
			options:       []fs.OpenOption{&fs.RangeOption{Start: -1, End: 4}},
		},
		{
			name:          "suffix range with unknown complete length",
			status:        http.StatusPartialContent,
			contentRange:  "bytes 6-9/*",
			contentLength: 4,
			options:       []fs.OpenOption{&fs.RangeOption{Start: -1, End: 4}},
		},
		{
			name:          "suffix range larger than representation",
			status:        http.StatusPartialContent,
			contentRange:  "bytes 0-9/10",
			contentLength: 10,
			options:       []fs.OpenOption{&fs.RangeOption{Start: -1, End: 20}},
		},
		{
			name:          "seek option",
			status:        http.StatusPartialContent,
			contentRange:  "bytes 2-9/10",
			contentLength: 8,
			options:       []fs.OpenOption{&fs.SeekOption{Offset: 2}},
		},
		{
			name:          "whole representation range",
			status:        http.StatusOK,
			contentLength: 10,
			options:       []fs.OpenOption{&fs.RangeOption{Start: 0, End: 9}},
		},
		{
			name:          "open ended whole representation range with unknown size",
			status:        http.StatusOK,
			contentLength: -1,
			unknownSize:   true,
			options:       []fs.OpenOption{&fs.RangeOption{Start: 0, End: -1}},
		},
		{
			name:          "partial range ignored",
			status:        http.StatusOK,
			contentLength: 10,
			options:       []fs.OpenOption{&fs.RangeOption{Start: 2, End: 4}},
			wantErr:       true,
			wantErrorIs:   fs.ErrorRangeIgnored,
		},
		{
			name:          "whole range response has wrong length",
			status:        http.StatusOK,
			contentLength: 9,
			options:       []fs.OpenOption{&fs.RangeOption{Start: 0, End: 9}},
			wantErr:       true,
		},
		{
			name:          "no range requested",
			status:        http.StatusPartialContent,
			contentRange:  "bytes 2-4/10",
			contentLength: 3,
		},
		{
			name:          "missing content range",
			status:        http.StatusPartialContent,
			contentLength: 3,
			options:       []fs.OpenOption{&fs.RangeOption{Start: 2, End: 4}},
		},
		{
			name:          "wrong unit",
			status:        http.StatusPartialContent,
			contentRange:  "items 2-4/10",
			contentLength: 3,
			options:       []fs.OpenOption{&fs.RangeOption{Start: 2, End: 4}},
			wantErr:       true,
		},
		{
			name:          "wrong start",
			status:        http.StatusPartialContent,
			contentRange:  "bytes 0-2/10",
			contentLength: 3,
			options:       []fs.OpenOption{&fs.RangeOption{Start: 2, End: 4}},
			wantErr:       true,
		},
		{
			name:          "wrong end",
			status:        http.StatusPartialContent,
			contentRange:  "bytes 2-5/10",
			contentLength: 4,
			options:       []fs.OpenOption{&fs.RangeOption{Start: 2, End: 4}},
			wantErr:       true,
		},
		{
			name:          "wrong content length",
			status:        http.StatusPartialContent,
			contentRange:  "bytes 2-4/10",
			contentLength: 4,
			options:       []fs.OpenOption{&fs.RangeOption{Start: 2, End: 4}},
			wantErr:       true,
		},
		{
			name:          "invalid complete length",
			status:        http.StatusPartialContent,
			contentRange:  "bytes 2-10/10",
			contentLength: 9,
			options:       []fs.OpenOption{&fs.RangeOption{Start: 2, End: 10}},
			wantErr:       true,
		},
		{
			name:          "wrong complete length",
			status:        http.StatusPartialContent,
			contentRange:  "bytes 2-4/11",
			contentLength: 3,
			options:       []fs.OpenOption{&fs.RangeOption{Start: 2, End: 4}},
			wantErr:       true,
		},
		{
			name:          "unexpected successful status",
			status:        http.StatusNoContent,
			contentLength: 0,
			options:       []fs.OpenOption{&fs.RangeOption{Start: 2, End: 4}},
			wantErr:       true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			expectedSize := int64(10)
			if testCase.unknownSize {
				expectedSize = -1
			}
			resp := &http.Response{
				StatusCode:    testCase.status,
				Header:        make(http.Header),
				ContentLength: testCase.contentLength,
			}
			if testCase.contentRange != "" {
				resp.Header.Set("Content-Range", testCase.contentRange)
			}

			err := CheckContentRange(resp, testCase.options, expectedSize)
			if testCase.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			if testCase.wantErrorIs != nil {
				assert.ErrorIs(t, err, testCase.wantErrorIs)
			}
		})
	}
}

func TestCheckContentRangeMissingHeaderHTTPTest(t *testing.T) {
	body := make([]byte, 100)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(body)
	}))
	t.Cleanup(ts.Close)

	req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
	require.NoError(t, err)
	req.Header.Set("Range", "bytes=0-99")

	resp, err := ts.Client().Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })

	assert.Equal(t, http.StatusPartialContent, resp.StatusCode)
	assert.Empty(t, resp.Header.Get("Content-Range"))
	assert.Equal(t, int64(100), resp.ContentLength)

	err = CheckContentRange(resp, []fs.OpenOption{&fs.RangeOption{Start: 0, End: 99}}, -1)
	assert.NoError(t, err)

	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Len(t, got, 100)
}
