package makefiles

import (
	"math/rand"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFileName(t *testing.T) {
	oldRandSource, oldMin, oldMax := randSource, minFileNameLength, maxFileNameLength
	defer func() {
		randSource, minFileNameLength, maxFileNameLength = oldRandSource, oldMin, oldMax
	}()
	randSource = rand.New(rand.NewSource(1))

	for _, test := range []struct {
		min, max int
	}{
		{4, 12},
		{8, 8},
		{8, 4},
	} {
		minFileNameLength, maxFileNameLength = test.min, test.max
		for range 10 {
			name := fileName()
			assert.GreaterOrEqual(t, len(name), test.min, "%+v %q", test, name)
			assert.LessOrEqual(t, len(name), max(test.min, test.max), "%+v %q", test, name)
		}
	}
}
