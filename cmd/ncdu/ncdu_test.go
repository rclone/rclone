package ncdu

import (
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/assert"
)

// Hiding a box that shows a menu must disarm the menu, the same way
// closing it with Esc does. Otherwise a delete confirmation stays armed
// while invisible and the next Enter - even one meant to open a
// directory - runs it.
func TestToggleBoxOffDisarmsMenu(t *testing.T) {
	u := &UI{fsName: "test"}

	handlerFired := false
	u.boxMenu = []string{"cancel", "confirm"}
	u.boxMenuHandler = func(f fs.Fs, p string, o int) (string, error) {
		handlerFired = true
		return "", nil
	}
	u.boxMenuButton = 1 // "confirm" highlighted
	u.popupBox([]string{"Delete this file?"})

	// open the help box over the confirmation, then toggle it back off
	u.togglePopupBox(helpText())
	u.togglePopupBox(helpText())
	assert.False(t, u.showBox, "box should be hidden")

	// the key loop runs handleBoxOption on Enter whenever a menu is set,
	// without checking whether the box is visible
	if len(u.boxMenu) > 0 {
		u.handleBoxOption()
	}
	assert.False(t, handlerFired, "hidden confirmation must not run its handler")
}

// A new box replaces whatever the previous box showed, so it must also
// disarm the previous box's menu - the buttons are gone and Enter must
// not run an action for a box that is no longer there.
func TestReplaceBoxDisarmsMenu(t *testing.T) {
	u := &UI{fsName: "test"}

	handlerFired := false
	u.boxMenu = []string{"cancel", "confirm"}
	u.boxMenuHandler = func(f fs.Fs, p string, o int) (string, error) {
		handlerFired = true
		return "", nil
	}
	u.popupBox([]string{"Delete this file?"})

	u.togglePopupBox(helpText())
	assert.True(t, u.showBox, "help box should be shown")

	if len(u.boxMenu) > 0 {
		u.handleBoxOption()
	}
	assert.False(t, handlerFired, "replaced confirmation must not run its handler")
}
