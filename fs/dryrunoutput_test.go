package fs

import (
	"encoding/json"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Check it satisfies the interfaces
var (
	_ Flagger   = (*DryRunOutput)(nil)
	_ FlaggerNP = DryRunOutput(0)
)

func TestDryRunOutputString(t *testing.T) {
	for _, test := range []struct {
		in   DryRunOutput
		want string
	}{
		{DryRunOutputLog, "LOG"},
		{DryRunOutputList, "LIST"},
		{DryRunOutputNone, "NONE"},
		{99, "Unknown(99)"},
	} {
		assert.Equal(t, test.want, test.in.String(), test.in)
	}
}

func TestDryRunOutputSet(t *testing.T) {
	for _, test := range []struct {
		in          string
		want        DryRunOutput
		expectError bool
	}{
		{"log", DryRunOutputLog, false},
		{"LIST", DryRunOutputList, false},
		{"None", DryRunOutputNone, false},
		{"INVALID", 0, true},
	} {
		dro := DryRunOutput(0)
		err := dro.Set(test.in)
		if test.expectError {
			require.Error(t, err, test.in)
		} else {
			require.NoError(t, err, test.in)
		}
		assert.Equal(t, test.want, dro, test.in)
	}
}

func TestDryRunOutputUnmarshalJSON(t *testing.T) {
	for _, test := range []struct {
		in          string
		want        DryRunOutput
		expectError bool
	}{
		{`"log"`, DryRunOutputLog, false},
		{`"LIST"`, DryRunOutputList, false},
		{`"None"`, DryRunOutputNone, false},
		{`"Invalid"`, 0, true},
		{strconv.Itoa(int(DryRunOutputLog)), DryRunOutputLog, false},
		{strconv.Itoa(int(DryRunOutputList)), DryRunOutputList, false},
		{`99`, 0, true},
		{`-99`, 0, true},
	} {
		var dro DryRunOutput
		err := json.Unmarshal([]byte(test.in), &dro)
		if test.expectError {
			require.Error(t, err, test.in)
		} else {
			require.NoError(t, err, test.in)
		}
		assert.Equal(t, test.want, dro, test.in)
	}
}
