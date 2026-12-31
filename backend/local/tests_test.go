package local

import (
	"path/filepath"
	"runtime"
	"testing"

	"github.com/rclone/rclone/lib/encoder"
)

// Test Windows character replacements
var testsWindows = [][2]string{
	{`c:\temp`, `c:\temp`},
	{`\\?\UNC\theserver\dir\file.txt`, `\\?\UNC\theserver\dir\file.txt`},
	{`//?/UNC/theserver/dir\file.txt`, `\\?\UNC\theserver\dir\file.txt`},
	{`c:/temp`, `c:\temp`},
	{`C:/temp/file.txt`, `C:\temp\file.txt`},
	{`c:\!\"#¤%&/()=;:*^?+-`, `c:\!\＂#¤%&\()=;：＊^？+-`},
	{`c:\<>"|?*:&\<>"|?*:&\<>"|?*:&`, `c:\＜＞＂｜？＊：&\＜＞＂｜？＊：&\＜＞＂｜？＊：&`},
}

func TestCleanWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skipf("windows only")
	}
	for _, test := range testsWindows {
		got := cleanRootPath(test[0], true, encoder.OS)
		expect := test[1]
		if got != expect {
			t.Fatalf("got %q, expected %q", got, expect)
		}
	}
}

// Relative roots must stay relative so the OS resolves them against the
// live working directory rather than a canonicalised string that may no
// longer refer to the same directory (#9510).
var testsRelative = [][2]string{
	{".", "."},
	{"./", "."},
	{"sub/dir", "sub/dir"},
	{"sub/dir/", "sub/dir"},
	{"./sub/dir", "sub/dir"},
	{"sub/../dir", "dir"},
	{"..", ".."},
}

func TestCleanRootPathRelative(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("non-windows only")
	}
	for _, test := range testsRelative {
		got := cleanRootPath(test[0], true, encoder.OS)
		expect := test[1]
		if got != expect {
			t.Fatalf("got %q, expected %q", got, expect)
		}
	}
}

func TestIsRootPath(t *testing.T) {
	root := t.TempDir()
	type testCase struct {
		name string
		root string
		path string
		want bool
	}
	tests := []testCase{
		{"same path", root, root, true},
		{"trailing separator", root, root + string(filepath.Separator), true},
		{"child", root, filepath.Join(root, "autorun.inf"), false},
	}
	if runtime.GOOS == "windows" {
		root = `\\?\UNC\server\share`
		tests = append(tests,
			testCase{"extended UNC share root", root, root + `\`, true},
			testCase{"extended UNC child", root, filepath.Join(root, "autorun.inf"), false},
		)
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := &Fs{root: test.root}
			if got := f.isRootPath(test.path); got != test.want {
				t.Errorf("isRootPath(%q) = %v, want %v", test.path, got, test.want)
			}
		})
	}
}

func TestIsRootPathStrings(t *testing.T) {
	tests := []struct {
		name    string
		root    string
		path    string
		windows bool
		want    bool
	}{
		{"extended UNC trailing separator", `\\?\UNC\server\share`, `\\?\UNC\server\share\`, true, true},
		{"extended UNC case insensitive", `\\?\UNC\server\share`, `\\?\unc\SERVER\SHARE`, true, true},
		{"extended UNC child", `\\?\UNC\server\share`, `\\?\UNC\server\share\autorun.inf`, true, false},
		{"drive root trailing separator", `C:\`, `c:/`, true, true},
		{"drive root distinct from drive relative", `C:\`, `C:`, true, false},
		{"POSIX trailing separator", "/root", "/root/", false, true},
		{"POSIX child", "/root", "/root/file", false, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := sameRootPath(test.root, test.path, test.windows); got != test.want {
				t.Errorf("sameRootPath(%q, %q, %v) = %v, want %v", test.root, test.path, test.windows, got, test.want)
			}
		})
	}
}

func TestLocalPathCanonicalizesRoot(t *testing.T) {
	root := t.TempDir()
	f := &Fs{root: root}
	localPath, err := f.localPath("")
	if err != nil {
		t.Fatal(err)
	}
	if localPath != root {
		t.Errorf("localPath(\"\") = %q, want %q", localPath, root)
	}
	localPath, err = f.localPath(".")
	if err != nil {
		t.Fatal(err)
	}
	if localPath != root {
		t.Errorf("localPath(\".\") = %q, want %q", localPath, root)
	}
	localPath, err = f.localPath("autorun.inf")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "autorun.inf"); localPath != want {
		t.Errorf("localPath(\"autorun.inf\") = %q, want %q", localPath, want)
	}
	if _, err = f.localPath("../outside"); err == nil {
		t.Error("localPath(\"../outside\") unexpectedly succeeded")
	}

	if runtime.GOOS == "windows" {
		f.root = `\\?\UNC\server\share`
		localPath, err = f.localPath("")
		if err != nil {
			t.Fatal(err)
		}
		if localPath != f.root {
			t.Errorf("localPath(\"\") = %q, want canonical UNC root %q", localPath, f.root)
		}
	}
}
