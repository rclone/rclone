//go:build !plan9 && !js && !aix

package tui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/backend/overview"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configfile"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	// Never touch the config file of the user
	dir, err := os.MkdirTemp("", "rclone-tui-test")
	if err != nil {
		panic(err)
	}
	if err := config.SetConfigPath(filepath.Join(dir, "rclone.conf")); err != nil {
		panic(err)
	}
	configfile.Install()
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// harness runs the app like Bubble Tea does, but without a terminal
type harness struct {
	t    *testing.T
	a    *app
	msgs chan tea.Msg
	// noWait stops settle waiting for running jobs
	noWait bool
}

func newHarness(t *testing.T, left, right string) *harness {
	l := remotesLocation
	if left != "" {
		var err error
		l, err = parseLocation(left)
		require.NoError(t, err)
	}
	r, err := parseLocation(right)
	require.NoError(t, err)
	h := &harness{t: t, msgs: make(chan tea.Msg, 1000)}
	h.a = newApp(context.Background(), l, r)
	h.a.send = func(msg tea.Msg) { h.msgs <- msg }
	h.update(tea.WindowSizeMsg{Width: 120, Height: 30})
	h.run(h.a.Init())
	h.settle()
	return h
}

// run runs cmd in the background and queues its message
func (h *harness) run(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	go func() {
		msg := cmd()
		switch msg := msg.(type) {
		case nil, tickMsg, spinner.TickMsg:
			// Timers are not needed in tests
		case tea.BatchMsg:
			for _, c := range msg {
				h.run(c)
			}
		default:
			h.msgs <- msg
		}
	}()
}

func (h *harness) update(msg tea.Msg) {
	_, cmd := h.a.Update(msg)
	h.run(cmd)
}

// settle handles messages until none arrive for a short time
func (h *harness) settle() {
	for {
		select {
		case msg := <-h.msgs:
			h.update(msg)
		case <-time.After(150 * time.Millisecond):
			if !h.busy() {
				return
			}
		}
	}
}

// busy reports whether a listing or job is still running
func (h *harness) busy() bool {
	if h.a.runningJobs() > 0 && !h.noWait {
		return true
	}
	for _, p := range h.a.panes {
		if p.loading {
			return true
		}
	}
	for _, o := range h.a.overlays {
		if w, ok := o.(*wizard); ok && w.working {
			return true
		}
	}
	return false
}

var namedKeys = map[string]rune{
	"enter":     tea.KeyEnter,
	"esc":       tea.KeyEscape,
	"tab":       tea.KeyTab,
	"up":        tea.KeyUp,
	"down":      tea.KeyDown,
	"left":      tea.KeyLeft,
	"right":     tea.KeyRight,
	"backspace": tea.KeyBackspace,
	"f5":        tea.KeyF5,
}

// press sends key presses, for example "j", "enter" or "ctrl+a"
func (h *harness) press(keys ...string) {
	for _, k := range keys {
		var key tea.Key
		switch {
		case k == "space":
			key = tea.Key{Code: tea.KeySpace, Text: " "}
		case strings.HasPrefix(k, "ctrl+"):
			key = tea.Key{Code: rune(k[5]), Mod: tea.ModCtrl}
		case namedKeys[k] != 0:
			key = tea.Key{Code: namedKeys[k]}
		default:
			r := []rune(k)
			key = tea.Key{Code: r[0], Text: k}
		}
		h.update(tea.KeyPressMsg(key))
		h.settle()
	}
}

// screen returns the screen as plain text
func (h *harness) screen() string {
	return ansi.Strip(h.a.render())
}

// moveTo puts the cursor of the active pane on name
func (h *harness) moveTo(name string) {
	p := h.a.panes[h.a.active]
	for row := 0; row < p.rowCount(); row++ {
		if e := p.entryAt(row); e != nil && e.name == name {
			p.moveTo(row)
			return
		}
	}
	h.t.Fatalf("%q not found in %s:\n%s", name, p.loc, h.screen())
}

// typeText types s one character at a time
func (h *harness) typeText(s string) {
	for _, r := range s {
		h.update(tea.KeyPressMsg(tea.Key{Code: r, Text: string(r)}))
	}
	h.settle()
}

// click clicks the first place where text is on the screen
func (h *harness) click(text string) {
	h.t.Helper()
	for y, line := range strings.Split(h.screen(), "\n") {
		if i := strings.Index(line, text); i >= 0 {
			h.update(tea.MouseClickMsg(tea.Mouse{X: len([]rune(line[:i])), Y: y, Button: tea.MouseLeft}))
			h.settle()
			return
		}
	}
	h.t.Fatalf("%q is not on the screen:\n%s", text, h.screen())
}

// writeFiles makes files from "path=content" pairs inside dir
func writeFiles(t *testing.T, dir string, files ...string) {
	for _, file := range files {
		name, content, _ := strings.Cut(file, "=")
		p := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o777))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o666))
	}
}

// files returns the files inside dir as "path=content" pairs
func files(t *testing.T, dir string) []string {
	var out []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		out = append(out, filepath.ToSlash(rel)+"="+string(data))
		return err
	})
	require.NoError(t, err)
	return out
}

func TestCopyAndMoveTheSelection(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "a.txt=hello", "b.txt=world", "dir/c.txt=!", "skip.txt=no")
	h := newHarness(t, src, dst)

	h.moveTo("a.txt")
	h.press("space")
	h.moveTo("dir")
	h.press("space")
	h.press("c", "enter")
	assert.Equal(t, []string{"a.txt=hello", "dir/c.txt=!"}, files(t, dst))

	h.moveTo("b.txt")
	h.press("m", "enter")
	assert.Equal(t, []string{"a.txt=hello", "b.txt=world", "dir/c.txt=!"}, files(t, dst))
	assert.Equal(t, []string{"a.txt=hello", "dir/c.txt=!", "skip.txt=no"}, files(t, src))
}

func TestCopyFromFindResultsKeepsPaths(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "a/b/x.jpg=1", "y.jpg=2", "a/notes.txt=3")
	h := newHarness(t, src, dst)

	h.press("f")
	h.typeText("*.jpg")
	h.press("enter", "ctrl+a", "c", "enter")
	assert.Equal(t, []string{"a/b/x.jpg=1", "y.jpg=2"}, files(t, dst))
}

func TestDeleteOnlyAfterYes(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "keep.txt=1", "remove.txt=2", "sub/x.txt=3")
	h := newHarness(t, dir, t.TempDir())

	// Enter takes the default answer, which is No
	h.moveTo("remove.txt")
	h.press("d", "enter")
	h.press("d", "esc")
	assert.Equal(t, []string{"keep.txt=1", "remove.txt=2", "sub/x.txt=3"}, files(t, dir))

	h.press("d", "y")
	assert.Equal(t, []string{"keep.txt=1", "sub/x.txt=3"}, files(t, dir))

	h.moveTo("sub")
	h.press("d", "y")
	assert.Equal(t, []string{"keep.txt=1"}, files(t, dir))
	assert.NoDirExists(t, filepath.Join(dir, "sub"))
}

func TestSyncChangesNothingUntilConfirmed(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "a.txt=a", "b.txt=b")
	writeFiles(t, dst, "a.txt=a", "extra.txt=x")
	h := newHarness(t, src, dst)

	h.press("s")
	assert.Equal(t, []string{"a.txt=a", "extra.txt=x"}, files(t, dst))
	h.press("esc")
	assert.Equal(t, []string{"a.txt=a", "extra.txt=x"}, files(t, dst))

	h.press("s", "y")
	assert.Equal(t, []string{"a.txt=a", "b.txt=b"}, files(t, dst))
	assert.Equal(t, []string{"a.txt=a", "b.txt=b"}, files(t, src))
}

func TestAskBeforeReplacing(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "fresh.txt=new", "keep.txt=new", "replace.txt=new")
	writeFiles(t, dst, "keep.txt=old", "replace.txt=old")
	h := newHarness(t, src, dst)

	h.press("ctrl+a", "c")
	h.click("Ask before replacing")
	// Each file that exists is asked about in name order
	h.press("enter", "s", "r")
	assert.Equal(t, []string{"fresh.txt=new", "keep.txt=old", "replace.txt=new"}, files(t, dst))
}

func TestReadOnlyAndDryRunChangeNothing(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		wantSrc []string
		wantDst []string
		wantDir bool
	}{
		{"normal", []string{"copy.txt=1"}, []string{"copy.txt=1"}, true},
		{"read-only", []string{"copy.txt=1", "delete.txt=2"}, nil, false},
		{"dry-run", []string{"copy.txt=1", "delete.txt=2"}, nil, false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			if tc.mode == "dry-run" {
				ci := fs.GetConfig(context.Background())
				ci.DryRun = true
				t.Cleanup(func() { ci.DryRun = false })
			}
			src, dst := t.TempDir(), t.TempDir()
			writeFiles(t, src, "copy.txt=1", "delete.txt=2")
			h := newHarness(t, src, dst)
			h.a.readOnly = tc.mode == "read-only"
			windowOpen := func() bool { return len(h.a.overlays) > 0 }

			// Each action is confirmed if its window opens
			h.moveTo("copy.txt")
			h.press("c")
			if windowOpen() {
				h.press("enter")
			}
			h.moveTo("delete.txt")
			h.press("d")
			if windowOpen() {
				h.press("y")
			}
			h.press("n")
			if windowOpen() {
				h.typeText("newdir")
				h.press("enter")
			}

			assert.Equal(t, tc.wantSrc, files(t, src))
			assert.Equal(t, tc.wantDst, files(t, dst))
			_, err := os.Stat(filepath.Join(src, "newdir"))
			assert.Equal(t, tc.wantDir, err == nil)
		})
	}
}

// The wizard tests set up remotes of this backend
func init() {
	fs.Register(&fs.RegInfo{
		Name:        "tuitest",
		Description: "Backend for the rclone tui tests",
		Overview:    &overview.BackendConfig{},
		NewFs: func(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
			return nil, errors.New("not a real backend")
		},
		Options: []fs.Option{{
			Name:     "user",
			Help:     "User name.",
			Required: true,
		}, {
			Name:       "pass",
			Help:       "Password.",
			IsPassword: true,
		}, {
			Name:    "region",
			Help:    "Region to use.",
			Default: "eu",
			Examples: []fs.OptionExample{
				{Value: "eu", Help: "Europe"},
				{Value: "us", Help: "United States"},
			},
			Exclusive: true,
		}},
	})
}

func TestNewRemoteIsSavedWithPasswordObscured(t *testing.T) {
	h := newHarness(t, "", t.TempDir())
	h.press("n")
	h.typeText("myremote")
	h.press("enter")
	h.typeText("tuitest")
	h.press("enter")
	h.typeText("alice")
	h.press("enter")
	h.typeText("secret")
	h.press("enter")
	h.press("down", "enter")
	// Edit advanced config? No is the default
	h.press("enter")

	assert.Equal(t, "alice", config.GetValue("myremote", "user"))
	assert.Equal(t, "us", config.GetValue("myremote", "region"))
	pass := config.GetValue("myremote", "pass")
	assert.NotEqual(t, "secret", pass)
	revealed, err := obscure.Reveal(pass)
	require.NoError(t, err)
	assert.Equal(t, "secret", revealed)
}

func TestEscOnNewRemoteRemovesIt(t *testing.T) {
	h := newHarness(t, "", t.TempDir())
	h.press("n")
	h.typeText("halfdone")
	h.press("enter")
	h.typeText("tuitest")
	h.press("enter")
	require.True(t, config.LoadedData().HasSection("halfdone"))

	h.press("esc")
	assert.False(t, config.LoadedData().HasSection("halfdone"))
}
