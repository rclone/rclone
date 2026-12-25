package s3

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuthlistResolver(t *testing.T) {
	for _, test := range []struct {
		name    string
		in      []string
		want    map[string]string
		wantErr string
	}{
		{name: "none", in: nil, want: map[string]string{}},
		{name: "one", in: []string{"key,secret"}, want: map[string]string{"key": "secret"}},
		{name: "two", in: []string{"key1,secret1", "key2,secret2"}, want: map[string]string{"key1": "secret1", "key2": "secret2"}},
		{name: "shortest", in: []string{"abc,s"}, want: map[string]string{"abc": "s"}},
		{name: "no comma", in: []string{"key"}, wantErr: "expecting a single comma"},
		{name: "two commas", in: []string{"key,sec,ret"}, wantErr: "expecting a single comma"},
		{name: "short access key", in: []string{"ab,secret"}, wantErr: "access key must be at least 3 characters"},
		{name: "empty access key", in: []string{",secret"}, wantErr: "access key must be at least 3 characters"},
		{name: "empty secret key", in: []string{"key,"}, wantErr: "secret key must not be empty"},
		{name: "second pair bad", in: []string{"key1,secret1", "key2,"}, wantErr: "secret key must not be empty"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := authlistResolver(test.in)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}
