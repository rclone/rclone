package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/rclone/rclone/lib/terminal"
)

func TestPrintProgressKeepsIndentation(t *testing.T) {
	terminal.Start()
	oldOut := terminal.Out
	oldNlines := nlines
	t.Cleanup(func() {
		terminal.Out = oldOut
		nlines = oldNlines
	})

	var buf bytes.Buffer
	terminal.Out = &buf

	nlines = 0
	printProgress("        6 copy newfile.txt\n")
	printProgress("    27289 copy dnsmasq.conf\n")
	out := buf.String()
	if !strings.Contains(out, "        6 copy newfile.txt\n") {
		t.Errorf("leading spaces of first message not preserved, got %q", out)
	}
	if !strings.Contains(out, "    27289 copy dnsmasq.conf\n") {
		t.Errorf("leading spaces of second message not preserved, got %q", out)
	}

	// A message containing only whitespace should be treated as no message
	buf.Reset()
	nlines = 0
	printProgress("")
	emptyOut := buf.String()
	buf.Reset()
	nlines = 0
	printProgress("  \n")
	if got := buf.String(); got != emptyOut {
		t.Errorf("whitespace-only message rendered differently from empty message:\ngot  %q\nwant %q", got, emptyOut)
	}
}
