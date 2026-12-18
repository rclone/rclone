package makefiles

import (
	"math/rand"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFileName(t *testing.T) {
	oldRandSource, oldMin, oldMax, oldFileNames := randSource, minFileNameLength, maxFileNameLength, fileNames
	defer func() {
		randSource, minFileNameLength, maxFileNameLength, fileNames = oldRandSource, oldMin, oldMax, oldFileNames
	}()
	randSource = rand.New(rand.NewSource(1))

	// Default lengths have plenty of names
	minFileNameLength, maxFileNameLength = 4, 12
	fileNames = map[string]struct{}{}
	for range 1000 {
		name, err := fileName()
		require.NoError(t, err)
		assert.True(t, len(name) >= 4 && len(name) < 12, name)
	}
	assert.Len(t, fileNames, 1000)

	// Length 1 names are one of 21 consonants so run out
	minFileNameLength, maxFileNameLength = 1, 2
	fileNames = map[string]struct{}{}
	for range 21 {
		name, err := fileName()
		require.NoError(t, err)
		assert.Len(t, name, 1)
	}
	assert.Len(t, fileNames, 21)
	_, err := fileName()
	assert.ErrorContains(t, err, "no unused name found")
	assert.Len(t, fileNames, 21)
}
