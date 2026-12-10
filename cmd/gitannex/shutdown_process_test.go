package gitannex

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	rclonecmd "github.com/rclone/rclone/cmd"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/cache"
	"github.com/rclone/rclone/lib/exitcode"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

const shutdownProcessEnv = "RCLONE_GITANNEX_SHUTDOWN_PROCESS"
const shutdownProcessGrace = 150 * time.Millisecond

type shutdownProcess struct {
	cmd      *exec.Cmd
	stdin    *os.File
	stdout   *os.File
	stderr   *os.File
	barriers *bufio.Reader
	output   *bufio.Reader
	source   string
	raceLog  string
	done     chan struct{}
	err      error
	tasks    sync.WaitGroup
}

func startShutdownProcess(t *testing.T, scenario string) *shutdownProcess {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("subprocess entry barriers require exec.Cmd.ExtraFiles")
	}
	newPipe := func() (*os.File, *os.File) {
		t.Helper()
		r, w, err := os.Pipe()
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = r.Close()
			_ = w.Close()
		})
		return r, w
	}
	stdinR, stdinW := newPipe()
	stdoutR, stdoutW := newPipe()
	stderrR, stderrW := newPipe()
	barrierR, barrierW := newPipe()
	dir := t.TempDir()
	source := filepath.Join(dir, "source")
	require.NoError(t, os.WriteFile(source, []byte("blocked backend transfer"), 0600))
	remote := filepath.Join(dir, "remote")
	require.NoError(t, os.Mkdir(remote, 0700))
	raceLog := filepath.Join(dir, "race")
	cmd := exec.Command(os.Args[0], "-test.run=^TestCommandShutdownProcessHelper$")
	// Exit status 1 skips race finalization, and stderr may deliberately block.
	// A separate report file makes either case observable by the parent.
	cmd.Env = append(os.Environ(), shutdownProcessEnv+"="+scenario, "RCLONE_GITANNEX_SHUTDOWN_DIR="+remote,
		"GORACE="+os.Getenv("GORACE")+" log_path="+raceLog)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdinR, stdoutW, stderrW
	cmd.ExtraFiles = []*os.File{barrierW}
	p := &shutdownProcess{
		cmd: cmd, stdin: stdinW, stdout: stdoutR, stderr: stderrR,
		barriers: bufio.NewReader(barrierR), output: bufio.NewReader(stdoutR), source: source, raceLog: raceLog, done: make(chan struct{}),
	}
	if scenario == "closed-stdout" {
		require.NoError(t, stdoutR.Close())
	}
	require.NoError(t, cmd.Start())
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			// A kill is only a test-failure fallback, never a successful shutdown.
			_ = cmd.Process.Kill()
			<-p.done
		}
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stderrR.Close()
		_ = barrierR.Close()
		joined := make(chan struct{})
		go func() { p.tasks.Wait(); close(joined) }()
		select {
		case <-joined:
		case <-time.After(5 * time.Second):
			t.Error("parent pipe operations did not return after cleanup")
		}
	})
	require.NoError(t, stdinR.Close())
	require.NoError(t, stdoutW.Close())
	require.NoError(t, stderrW.Close())
	require.NoError(t, barrierW.Close())
	return p
}

func (p *shutdownProcess) readLine(t *testing.T, reader *bufio.Reader) string {
	t.Helper()
	type result struct {
		line string
		err  error
	}
	read := make(chan result, 1)
	p.tasks.Add(1)
	go func() {
		defer p.tasks.Done()
		line, err := reader.ReadString('\n')
		read <- result{line, err}
	}()
	select {
	case got := <-read:
		require.NoError(t, got.err)
		return strings.TrimSuffix(got.line, "\n")
	case <-time.After(5 * time.Second):
		t.Fatal("child did not reach the expected pipe operation")
		return ""
	}
}

func (p *shutdownProcess) write(t *testing.T, message string) {
	t.Helper()
	written := make(chan error, 1)
	p.tasks.Add(1)
	go func() {
		defer p.tasks.Done()
		_, err := io.WriteString(p.stdin, message+"\n")
		written <- err
	}()
	select {
	case err := <-written:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("child did not consume its protocol input")
	}
}

func (p *shutdownProcess) entered(t *testing.T, operation string) {
	t.Helper()
	require.Equal(t, operation, p.readLine(t, p.barriers))
}

func (p *shutdownProcess) wait(t *testing.T, code int, timeout time.Duration) {
	t.Helper()
	select {
	case <-p.done:
	case <-time.After(timeout):
		t.Fatal("command did not exit within its shutdown grace; parent has not closed its pipes or killed it")
	}
	reports, err := filepath.Glob(p.raceLog + ".*")
	require.NoError(t, err)
	for _, report := range reports {
		data, err := os.ReadFile(report)
		require.NoError(t, err)
		t.Errorf("child race report:\n%s", data)
	}
	if code == 0 {
		require.NoError(t, p.err)
	} else {
		var exit *exec.ExitError
		require.ErrorAs(t, p.err, &exit)
		require.Equal(t, code, exit.ExitCode(), "command must exit with an error status, not panic or die from SIGPIPE")
	}
}

func (p *shutdownProcess) confirmPipeWrite(t *testing.T, pipe *os.File) {
	t.Helper()
	read := make(chan error, 1)
	p.tasks.Add(1)
	go func() {
		defer p.tasks.Done()
		var one [1]byte
		_, err := io.ReadFull(pipe, one[:])
		read <- err
	}()
	select {
	case err := <-read:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("writer signaled entry but did not write to its OS pipe")
	}
}

func TestCommandShutdownBounded(t *testing.T) {
	for _, scenario := range []string{"reader", "writer-error", "writer-eof", "extensions", "close", "backend-error", "backend-eof", "final-error", "stderr", "closed-stdout", "run-stuck"} {
		t.Run(scenario, func(t *testing.T) {
			p := startShutdownProcess(t, scenario)
			switch scenario {
			case "run-stuck":
				require.Equal(t, "VERSION 1", p.readLine(t, p.output))
				p.entered(t, "run")
				p.write(t, "ERROR stop blocked command runner")
				p.entered(t, "cleanup")
			case "reader":
				p.entered(t, "read")
			case "writer-error", "writer-eof":
				p.entered(t, "write")
				p.confirmPipeWrite(t, p.stdout)
				if scenario == "writer-eof" {
					require.NoError(t, p.stdin.Close())
				} else {
					p.write(t, "ERROR stop blocked VERSION")
				}
			case "extensions":
				require.Equal(t, "VERSION 1", p.readLine(t, p.output))
				p.write(t, "EXTENSIONS ASYNC")
				p.entered(t, "write")
				p.confirmPipeWrite(t, p.stdout)
				p.write(t, "ERROR stop blocked EXTENSIONS")
			case "close":
				require.Equal(t, "VERSION 1", p.readLine(t, p.output))
				p.write(t, "ERROR stop blocked Close")
				p.entered(t, "close")
			case "backend-error", "backend-eof":
				require.Equal(t, "VERSION 1", p.readLine(t, p.output))
				p.write(t, "EXTENSIONS ASYNC")
				require.Equal(t, "EXTENSIONS ASYNC", p.readLine(t, p.output))
				p.write(t, "J 1 TRANSFER STORE keyA "+p.source)
				p.entered(t, "put")
				if scenario == "backend-eof" {
					require.NoError(t, p.stdin.Close())
				} else {
					p.write(t, "ERROR stop blocked backend Put")
				}
			case "final-error":
				require.Equal(t, "VERSION 1", p.readLine(t, p.output))
				p.write(t, "ERROR stop blocked final diagnostic")
				require.NoError(t, p.stdin.Close())
				p.entered(t, "write")
				p.confirmPipeWrite(t, p.stdout)
			case "stderr":
				require.Equal(t, "VERSION 1", p.readLine(t, p.output))
				p.entered(t, "stderr")
				p.confirmPipeWrite(t, p.stderr)
				p.write(t, "ERROR stop blocked stderr")
			}
			p.wait(t, exitcode.UncategorizedError, 5*time.Second)
		})
	}
}

func TestCommandShutdownCancelsWatchdog(t *testing.T) {
	p := startShutdownProcess(t, "normal")
	require.Equal(t, "VERSION 1", p.readLine(t, p.output))
	require.NoError(t, p.stdin.Close())
	p.entered(t, "returned")
	p.entered(t, "watchdog-canceled")
	p.wait(t, 0, 5*time.Second)
}

func TestCommandShutdownCobraPostRun(t *testing.T) {
	p := startShutdownProcess(t, "post-run")
	require.Equal(t, "VERSION 1", p.readLine(t, p.output))
	stopped := time.Now()
	require.NoError(t, p.stdin.Close())
	p.entered(t, "post-run")
	p.wait(t, exitcode.UncategorizedError, 8*time.Second)
	require.GreaterOrEqual(t, time.Since(stopped), 4*time.Second, "real command must use the default five-second grace")
}

type shutdownPipeReader struct {
	entered func(string)
	ready   chan struct{}
	once    sync.Once
}

func (r *shutdownPipeReader) Read(p []byte) (int, error) {
	r.once.Do(func() {
		r.entered("read")
		close(r.ready)
	})
	return os.Stdin.Read(p)
}

type shutdownPipeWriter struct {
	pipe    *os.File
	prefix  string
	name    string
	entered func(string)
}

func (w *shutdownPipeWriter) Write(p []byte) (int, error) {
	if !bytes.HasPrefix(p, []byte(w.prefix)) {
		return w.pipe.Write(p)
	}
	w.entered(w.name)
	// The parent reads one byte to prove this Write entered the real pipe,
	// then keeps the read end open without draining it.
	data := bytes.Repeat([]byte{'x'}, 64*1024)
	for {
		if _, err := w.pipe.Write(data); err != nil {
			return 0, err
		}
	}
}

type shutdownCloseReader struct {
	entered func(string)
}

func (r *shutdownCloseReader) Read(p []byte) (int, error) { return os.Stdin.Read(p) }

func (r *shutdownCloseReader) Close() error {
	r.entered("close")
	select {}
}

type shutdownBackend struct {
	fs.Fs
	features *fs.Features
	entered  func(string)
}

func (f *shutdownBackend) Features() *fs.Features { return f.features }

func (f *shutdownBackend) Put(context.Context, io.Reader, fs.ObjectInfo, ...fs.OpenOption) (fs.Object, error) {
	f.entered("put")
	select {}
}

type shutdownAfterReadWriter struct{ ready <-chan struct{} }

func (w shutdownAfterReadWriter) Write(p []byte) (int, error) {
	<-w.ready
	n, err := os.Stdout.Write(p)
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func TestCommandShutdownProcessHelper(t *testing.T) {
	scenario := os.Getenv(shutdownProcessEnv)
	if scenario == "" {
		return
	}
	barrier := os.NewFile(3, "shutdown-entry-barrier")
	entered := func(operation string) {
		_, err := fmt.Fprintln(barrier, operation)
		if err != nil {
			os.Exit(90)
		}
	}
	if scenario == "post-run" {
		rclonecmd.Root.PersistentPostRun = func(*cobra.Command, []string) {
			entered("post-run")
			select {}
		}
		rclonecmd.Root.SetArgs([]string{"gitannex"})
		require.NoError(t, rclonecmd.Root.Execute())
		os.Exit(0)
	}
	var reader io.Reader = os.Stdin
	var writer io.Writer = os.Stdout
	switch scenario {
	case "reader":
		r := &shutdownPipeReader{entered: entered, ready: make(chan struct{})}
		reader, writer = r, shutdownAfterReadWriter{ready: r.ready}
	case "writer-error", "writer-eof":
		writer = &shutdownPipeWriter{pipe: os.Stdout, name: "write", entered: entered}
	case "extensions":
		writer = &shutdownPipeWriter{pipe: os.Stdout, prefix: "EXTENSIONS", name: "write", entered: entered}
	case "final-error":
		writer = &shutdownPipeWriter{pipe: os.Stdout, prefix: "ERROR ", name: "write", entered: entered}
	case "close":
		reader = &shutdownCloseReader{entered: entered}
	}
	s := &server{session: newSession(reader, writer)}
	s.session.shutdownGrace = shutdownProcessGrace
	if scenario == "stderr" {
		s.session.verbose = true
		s.session.debugWriter = &shutdownPipeWriter{pipe: os.Stderr, name: "stderr", entered: entered}
	}
	if strings.HasPrefix(scenario, "backend-") {
		remote := os.Getenv("RCLONE_GITANNEX_SHUTDOWN_DIR")
		const testRemote = "shutdownlocal"
		t.Setenv("RCLONE_CONFIG_SHUTDOWNLOCAL_TYPE", "local")
		remoteName := testRemote + ":" + filepath.ToSlash(remote)
		backend, err := fs.NewFs(context.Background(), remoteName)
		require.NoError(t, err)
		features := *backend.Features()
		features.Copy, features.Move = nil, nil
		cache.Put(remoteName, &shutdownBackend{Fs: backend, features: &features, entered: entered})
		s.configsDone = true
		s.configRcloneRemoteName = testRemote
		s.configPrefix = filepath.ToSlash(remote)
		s.configRcloneLayout = string(layoutModeNodir)
	}
	run := s.run
	if scenario == "run-stuck" {
		run = func() error {
			s.session.startWriter()
			s.session.startReader()
			s.session.sendMsg("VERSION 1")
			entered("run")
			go func() {
				<-s.session.done
				entered("cleanup")
			}()
			select {}
		}
	}
	runCommand(s.session, run)
	if scenario == "normal" {
		entered("returned")
		<-time.After(3 * shutdownProcessGrace)
		entered("watchdog-canceled")
	}
	os.Exit(0)
}
