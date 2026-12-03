package operations

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFilenameFromContentDisposition(t *testing.T) {
	for _, test := range []struct {
		name   string
		header string
		want   string
	}{
		{"attachment", `attachment; filename="regular.txt"`, "regular.txt"},
		{"unknownDisposition", `other; filename="regular.txt"`, "regular.txt"},
		{"bareFilename", `filename=bare.txt`, "bare.txt"},
		{"bareQuotedFilename", `filename="space name.txt"`, "space name.txt"},
		{"bareWhitespace", ` FILENAME = "case.txt"`, "case.txt"},
		{"bareExtendedFilename", `filename*=UTF-8''caf%C3%A9.txt`, "café.txt"},
		{"bareContinuation", `filename*0="foo"; filename*1="bar.txt"`, "foobar.txt"},
		{"bareAdditionalParameter", `filename="extra.txt"; size=12`, "extra.txt"},
		{"bareLeadingParameter", `size=12; filename="extra.txt"`, "extra.txt"},
		{"bareUnixPath", `filename="folder/sub/nested.txt"`, "nested.txt"},
		{"bareWindowsPath", `filename="folder\\sub\\nested.txt"`, "nested.txt"},
		{"bareDot", `filename="."`, ""},
		{"bareDotDot", `filename=".."`, ""},
		{"bareRoot", `filename="/"`, ""},
		{"bareParent", `filename="../"`, ""},
		{"attachmentDot", `attachment; filename="."`, ""},
		{"attachmentRoot", `attachment; filename="/"`, ""},
		{"emptyHeader", ``, ""},
		{"emptyFilename", `filename=""`, ""},
		{"missingFilename", `attachment`, ""},
		{"emptyAttachmentFilename", `attachment; filename=""`, ""},
		{"malformedFilename", `filename="unterminated`, ""},
		{"malformedAttachmentFilename", `inline; filename="unterminated`, ""},
		{"duplicateFilename", `filename="one.txt"; filename="two.txt"`, ""},
		{"otherParameter", `other=value`, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := filenameFromContentDisposition(test.header)
			if test.want == "" {
				require.Error(t, err)
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}
