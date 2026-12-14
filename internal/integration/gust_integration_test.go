//go:build linux

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/dector/gust/internal/socket"
)

var gustBin string
var repoRoot string

func TestMain(m *testing.M) {
	_, file, _, _ := runtime.Caller(0)
	repoRoot = filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
	tmp, err := os.MkdirTemp("", "gust-integration-bin-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer os.RemoveAll(tmp)
	gustBin = filepath.Join(tmp, "gust")
	cmd := exec.Command("go", "build", "-o", gustBin, "./cmd/gust")
	cmd.Dir = repoRoot
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type gustProc struct {
	cmd *exec.Cmd
	out *lockedBuffer
}

func startGust(t *testing.T, root string, args ...string) *gustProc {
	t.Helper()
	cmd := exec.Command(gustBin, args...)
	cmd.Dir = root
	buf := &lockedBuffer{}
	cmd.Stdout = buf
	cmd.Stderr = buf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start gust: %v", err)
	}
	gp := &gustProc{cmd: cmd, out: buf}
	t.Cleanup(func() { gp.stop(t) })
	return gp
}

func (g *gustProc) stop(t *testing.T) {
	t.Helper()
	if g.cmd.ProcessState != nil {
		return
	}
	_ = g.cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- g.cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = g.cmd.Process.Kill()
		<-done
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func waitFor(t *testing.T, timeout time.Duration, check func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", msg)
}

func writeScript(t *testing.T, root, name, body string) string {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return "./" + name
}

func readCount(path string) int {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	return strings.Count(string(data), "run")
}

func socketRequest(t *testing.T, root string, req map[string]string) map[string]any {
	t.Helper()
	path, err := socket.Path(root)
	if err != nil {
		t.Fatal(err)
	}
	var conn net.Conn
	waitFor(t, 5*time.Second, func() bool {
		conn, err = net.Dial("unix", path)
		return err == nil
	}, "socket to accept connections")
	defer conn.Close()
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		t.Fatal(err)
	}
	var resp map[string]any
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestSpecRoundTripDoesNotLaunch(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	root := t.TempDir()
	importCmd := exec.CommandContext(ctx, gustBin, "spec", "import", "--", "-e", "touch launched", "-e", "sleep 30", "-TT")
	importCmd.Dir = root
	importCmd.Env = append(os.Environ(), "PORT=invalid")
	kdl, err := importCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("import: %v: %s", err, kdl)
	}
	exportCmd := exec.CommandContext(ctx, gustBin, "spec", "export", "-")
	exportCmd.Stdin = bytes.NewReader(kdl)
	exportCmd.Dir = root
	exportCmd.Env = importCmd.Env
	out, err := exportCmd.CombinedOutput()
	if err != nil || string(out) != "gust -e 'touch launched' -e 'sleep 30' -TT\n" {
		t.Fatalf("export: %v: %s", err, out)
	}
	if _, err := os.Stat(filepath.Join(root, "launched")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("launch marker stat: %v; want not exist", err)
	}
}

func TestGenericRerunnerWithoutPort(t *testing.T) {
	root := t.TempDir()
	runs := filepath.Join(root, "runs.txt")
	script := writeScript(t, root, "run.sh", "echo run >> runs.txt\ntrap 'exit 0' TERM\nwhile :; do sleep 1; done\n")
	gp := startGust(t, root, "-e", script)
	waitFor(t, 5*time.Second, func() bool { return readCount(runs) == 1 }, "initial generic run")
	var resp map[string]any
	waitFor(t, 5*time.Second, func() bool {
		resp = socketRequest(t, root, map[string]string{"action": "status"})
		return resp["state"] == "running"
	}, "running generic status")
	if resp["ok"] != true || int(resp["pid"].(float64)) == 0 {
		t.Fatalf("unexpected status: %#v; logs:\n%s", resp, gp.out.String())
	}
	if strings.Contains(gp.out.String(), "health check passed") {
		t.Fatalf("unexpected health success without -h; logs:\n%s", gp.out.String())
	}
}

func TestRepeatedExecRunsWholeSnippetsInOrder(t *testing.T) {
	root := t.TempDir()
	startGust(t, root, "--exclude.glob", "*.txt",
		"-e", `false; sleep 0.1; printf 'first\n' > steps.txt; cd /; exit 0 # end of first snippet`,
		"-e", `test "$(cat steps.txt)" = first || exit 9; printf 'second\n' >> steps.txt # end of second snippet`,
		"-e", `printf 'app\n' >> steps.txt; exec sleep 30`,
		"--e.after", `touch after.txt`)
	waitFor(t, 5*time.Second, func() bool {
		data, _ := os.ReadFile(filepath.Join(root, "steps.txt"))
		return string(data) == "first\nsecond\napp\n"
	}, "ordered startup")
	waitFor(t, 5*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(root, "after.txt"))
		return err == nil
	}, "after hook")
}

func TestRepeatedExecFailureSkipsLaterCommands(t *testing.T) {
	root := t.TempDir()
	const failure = `printf 'setup failed\n' >&2; exit 23`
	gp := startGust(t, root, "-e", "true", "-e", failure,
		"-e", "touch skipped", "-e", "touch app", "--e.after", "touch after")
	var logs map[string]any
	waitFor(t, 5*time.Second, func() bool {
		logs = socketRequest(t, root, map[string]string{"action": "logs"})
		return logs["code"] == float64(23)
	}, "failed -e output")
	if logs["phase"] != "exec" || logs["command"] != failure || logs["stderr"] != "setup failed\n" {
		t.Fatalf("unexpected logs: %#v; output:\n%s", logs, gp.out.String())
	}
	if status := socketRequest(t, root, map[string]string{"action": "status"}); status["state"] != "stopped" {
		t.Fatalf("unexpected status: %#v", status)
	}
	for _, name := range []string{"skipped", "app", "after"} {
		if _, err := os.Stat(filepath.Join(root, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s should not have started; stat error = %v", name, err)
		}
	}
}

func TestRepeatedExecGreenBlueSetupFailureKeepsServing(t *testing.T) {
	root := t.TempDir()
	server := writeHTTPServer(t, root, 0, "active app")
	const setup = `echo "$PORT" >> ports.txt; test ! -f fail.txt || exit 17`
	startGust(t, root, "-p", "?:?", "-h", "/health", "--green-blue", "--exclude.glob", "*.txt",
		"-e", setup, "-e", "exec go run "+server)
	var active map[string]any
	waitFor(t, 10*time.Second, func() bool {
		active = socketRequest(t, root, map[string]string{"action": "status"})
		return active["state"] == "running"
	}, "initial green-blue readiness")
	if err := os.WriteFile(filepath.Join(root, "fail.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if resp := socketRequest(t, root, map[string]string{"action": "rerun"}); resp["status"] != "queued" {
		t.Fatalf("rerun response: %#v", resp)
	}
	waitFor(t, 5*time.Second, func() bool {
		logs := socketRequest(t, root, map[string]string{"action": "logs"})
		return logs["code"] == float64(17) && logs["command"] == setup
	}, "replacement setup failure")
	status := socketRequest(t, root, map[string]string{"action": "status"})
	if status["state"] != "running" || status["pid"] != active["pid"] || status["version"] != active["version"] {
		t.Fatalf("replacement displaced the old app: before=%#v after=%#v", active, status)
	}
	data, err := os.ReadFile(filepath.Join(root, "ports.txt"))
	ports := strings.Fields(string(data))
	if err != nil || len(ports) != 2 || ports[0] != fmt.Sprintf("%.0f", active["app_port"]) || ports[0] == ports[1] {
		t.Fatalf("setup ports = %q, err = %v; want active port followed by a different port", data, err)
	}
	waitHTTP(t, fmt.Sprintf("http://127.0.0.1:%.0f/", active["proxy_port"]), "active app", 5*time.Second)
}

func TestRepeatedExecShutdownStopsSetup(t *testing.T) {
	root := t.TempDir()
	gp := startGust(t, root, "-e", `echo $$ > step.pid; exec sleep 30`, "-e", "touch app")
	var pid int
	waitFor(t, 5*time.Second, func() bool {
		data, _ := os.ReadFile(filepath.Join(root, "step.pid"))
		pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		return pid > 0
	}, "setup PID")
	gp.stop(t)
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("setup process %d was not reaped: %v", pid, err)
	}
	if _, err := os.Stat(filepath.Join(root, "app")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("app should not have started; stat error = %v", err)
	}
}

func TestSingleExecPreservesShellAndPID(t *testing.T) {
	root := t.TempDir()
	startGust(t, root, "--exclude", "shell.txt", "-e",
		`exec > shell.txt; false; cd /; printf '%s %s %s\n' "$0" "$PWD" "$$"; exec sleep 30 # trailing comment`)
	waitFor(t, 5*time.Second, func() bool {
		status := socketRequest(t, root, map[string]string{"action": "status"})
		if status["state"] != "running" {
			return false
		}
		data, err := os.ReadFile(filepath.Join(root, "shell.txt"))
		want := fmt.Sprintf("/bin/sh / %.0f\n", status["pid"])
		if err != nil || string(data) != want {
			t.Fatalf("shell output = %q, err = %v; want %q", data, err, want)
		}
		return true
	}, "running single -e")
}

func TestAppPortWithoutProxy(t *testing.T) {
	root := t.TempDir()
	port := freePort(t)
	server := writeHTTPServer(t, root, 0, "ok")
	gp := startGust(t, root, "-e", "go run "+server, "-p", strconv.Itoa(port), "-h", "/health")
	waitHTTP(t, fmt.Sprintf("http://127.0.0.1:%d/health", port), "ok", 10*time.Second)
	var resp map[string]any
	waitFor(t, 5*time.Second, func() bool {
		resp = socketRequest(t, root, map[string]string{"action": "status"})
		return resp["state"] == "running"
	}, "running app status")
	if resp["ok"] != true || int(resp["app_port"].(float64)) != port {
		t.Fatalf("unexpected status: %#v; logs:\n%s", resp, gp.out.String())
	}
	want := fmt.Sprintf("[gust] health check passed: http://127.0.0.1:%d/health", port)
	waitFor(t, 5*time.Second, func() bool { return strings.Contains(gp.out.String(), want) }, "health success log")
}

func TestRandomAppAndProxyPorts(t *testing.T) {
	root := t.TempDir()
	server := writeHTTPServer(t, root, 0, "<html>hello</html>")
	gp := startGust(t, root, "-e", "go run "+server, "-p", "?:?", "-h", "/health")
	var appPort, proxyPort int
	waitFor(t, 5*time.Second, func() bool {
		resp := socketRequest(t, root, map[string]string{"action": "status"})
		appPort, proxyPort = int(resp["app_port"].(float64)), int(resp["proxy_port"].(float64))
		return appPort > 0 && proxyPort > 0
	}, "random ports in status")
	if appPort == proxyPort {
		t.Fatalf("ports overlap: %d; logs:\n%s", appPort, gp.out.String())
	}
	body := waitHTTP(t, fmt.Sprintf("http://127.0.0.1:%d/", proxyPort), "__gust_reload", 10*time.Second)
	if !strings.Contains(body, "hello") {
		t.Fatalf("proxy body missing app response: %q; logs:\n%s", body, gp.out.String())
	}
}

func TestProxyModeInjectsAndForwards(t *testing.T) {
	root := t.TempDir()
	appPort := freePort(t)
	proxyPort := freePort(t)
	server := writeHTTPServer(t, root, 0, "<html>hello</html>")
	gp := startGust(t, root, "-e", "go run "+server, "-p", fmt.Sprintf("%d:%d", appPort, proxyPort), "-h", "/health")
	body := waitHTTP(t, fmt.Sprintf("http://127.0.0.1:%d/", proxyPort), "__gust_reload", 10*time.Second)
	if !strings.Contains(body, "hello") {
		t.Fatalf("proxy body did not include app response: %q; logs:\n%s", body, gp.out.String())
	}
}

func TestFilesystemTriggeredRerun(t *testing.T) {
	root := t.TempDir()
	runs := filepath.Join(root, "runs.txt")
	script := writeScript(t, root, "run.sh", "echo run >> runs.txt\ntrap 'exit 0' TERM\nwhile :; do sleep 1; done\n")
	gp := startGust(t, root, "-e", script)
	waitFor(t, 5*time.Second, func() bool { return readCount(runs) == 1 }, "initial run")
	if err := os.WriteFile(filepath.Join(root, "watched.txt"), []byte("change"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 8*time.Second, func() bool { return readCount(runs) >= 2 }, "filesystem rerun")
	if strings.Contains(gp.out.String(), "restart failed") {
		t.Fatalf("unexpected restart failure:\n%s", gp.out.String())
	}
}

func TestSocketTriggeredRerun(t *testing.T) {
	root := t.TempDir()
	runs := filepath.Join(root, "runs.txt")
	script := writeScript(t, root, "run.sh", "echo run >> runs.txt\ntrap 'exit 0' TERM\nwhile :; do sleep 1; done\n")
	gp := startGust(t, root, "-e", script)
	waitFor(t, 5*time.Second, func() bool { return readCount(runs) == 1 }, "initial run")
	resp := socketRequest(t, root, map[string]string{"action": "rerun"})
	if resp["ok"] != true || resp["status"] != "queued" {
		t.Fatalf("unexpected rerun response: %#v", resp)
	}
	waitFor(t, 8*time.Second, func() bool { return readCount(runs) >= 2 }, "socket rerun")
	if strings.Contains(gp.out.String(), "restart failed") {
		t.Fatalf("unexpected restart failure:\n%s", gp.out.String())
	}
}

func TestChildExitWaitsForNextTrigger(t *testing.T) {
	root := t.TempDir()
	runs := filepath.Join(root, "runs.txt")
	script := writeScript(t, root, "run.sh", "echo run >> runs.txt\n")
	startGust(t, root, "-e", script)
	waitFor(t, 5*time.Second, func() bool { return readCount(runs) == 1 }, "first self-exit")
	waitFor(t, 5*time.Second, func() bool {
		resp := socketRequest(t, root, map[string]string{"action": "status"})
		return resp["state"] == "stopped"
	}, "stopped status after child exit")
	resp := socketRequest(t, root, map[string]string{"action": "rerun"})
	if resp["ok"] != true {
		t.Fatalf("unexpected rerun response: %#v", resp)
	}
	waitFor(t, 5*time.Second, func() bool { return readCount(runs) == 2 }, "rerun after self-exit")
}

func TestHealthFailureErrors(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		root := t.TempDir()
		port := freePort(t)
		script := writeScript(t, root, "run.sh", "trap 'exit 0' TERM\nwhile :; do sleep 1; done\n")
		gp := startGust(t, root, "-e", script, "-p", strconv.Itoa(port), "-h", "/health")
		waitFor(t, 13*time.Second, func() bool { return strings.Contains(gp.out.String(), "health check timed out") }, "health timeout log")
		if strings.Contains(gp.out.String(), "health check passed") {
			t.Fatalf("unexpected health success after timeout; logs:\n%s", gp.out.String())
		}
	})
	t.Run("app exits before health", func(t *testing.T) {
		root := t.TempDir()
		appPort := freePort(t)
		proxyPort := freePort(t)
		script := writeScript(t, root, "run.sh", "echo run\n")
		startGust(t, root, "-e", script, "-p", fmt.Sprintf("%d:%d", appPort, proxyPort), "-h", "/health")
		waitFor(t, 5*time.Second, func() bool {
			resp := socketRequest(t, root, map[string]string{"action": "status"})
			return resp["state"] == "stopped"
		}, "stopped status after app exits before health")
		msg := readBrowserMessage(t, fmt.Sprintf("ws://127.0.0.1:%d/__gust/ws", proxyPort))
		if msg["type"] != "error" {
			t.Fatalf("unexpected browser message: %#v", msg)
		}
	})
}

func TestProxyUnavailableToReadyRetries(t *testing.T) {
	root := t.TempDir()
	appPort := freePort(t)
	proxyPort := freePort(t)
	server := writeHTTPServer(t, root, 1200*time.Millisecond, "ready")
	gp := startGust(t, root, "-e", "go run "+server, "-p", fmt.Sprintf("%d:%d", appPort, proxyPort))
	waitFor(t, 5*time.Second, func() bool { return strings.Contains(gp.out.String(), "proxy (browser): http://") }, "proxy startup log")
	body := waitHTTP(t, fmt.Sprintf("http://127.0.0.1:%d/", proxyPort), "ready", 10*time.Second)
	if strings.Contains(body, "__gust_reload") {
		// Non-HTML body must not be injected.
		t.Fatalf("unexpected injection for plain response: %q", body)
	}
}

func TestCommentsOptIn(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		want string
		code int
	}{
		{name: "disabled", want: "comments_disabled", code: 1},
		{name: "enabled", args: []string{"--optin", "comments"}, want: "[]", code: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			run := writeScript(t, root, "run.sh", "trap 'exit 0' TERM\nwhile :; do sleep 1; done\n")
			args := append([]string{"-e", run}, tt.args...)
			gp := startGust(t, root, args...)
			waitFor(t, 5*time.Second, func() bool {
				return strings.Contains(gp.out.String(), "socket (control):")
			}, "gust socket startup")
			out, code := ctlCommand(t, root, "comments", "--pending")
			if code != tt.code || !strings.Contains(out, tt.want) {
				t.Fatalf("comments: code=%d out=%q; logs:\n%s", code, out, gp.out.String())
			}
		})
	}
}

func TestCtlPauseAndResume(t *testing.T) {
	root := t.TempDir()
	stateDir := t.TempDir()
	runs := filepath.Join(stateDir, "runs.txt")
	watched := filepath.Join(root, "watched.txt")
	script := writeScript(t, root, "run.sh", "echo run >> "+runs+"\ntrap 'exit 0' TERM\nwhile :; do sleep 1; done\n")
	gp := startGust(t, root, "-e", script)
	waitFor(t, 5*time.Second, func() bool { return readCount(runs) == 1 }, "initial run")

	out, code := ctlCommand(t, root, "pause")
	if code != 0 || !strings.Contains(out, "auto_reload: paused") {
		t.Fatalf("pause: code=%d out=%q; logs:\n%s", code, out, gp.out.String())
	}

	if err := os.WriteFile(watched, []byte("change"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	if got := readCount(runs); got != 1 {
		t.Fatalf("runs while paused = %d, want 1", got)
	}

	out, code = ctlCommand(t, root, "status")
	if code != 0 || !strings.Contains(out, "auto_reload: paused") {
		t.Fatalf("status: code=%d out=%q", code, out)
	}

	out, code = ctlCommand(t, root, "rerun")
	if code != 0 || !strings.Contains(out, "status: queued") {
		t.Fatalf("rerun: code=%d out=%q", code, out)
	}
	waitFor(t, 8*time.Second, func() bool { return readCount(runs) == 2 }, "manual rerun while paused")

	out, code = ctlCommand(t, root, "resume")
	if code != 0 || !strings.Contains(out, "auto_reload: active") {
		t.Fatalf("resume: code=%d out=%q", code, out)
	}

	if err := os.WriteFile(watched, []byte("change2"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 8*time.Second, func() bool { return readCount(runs) >= 3 }, "filesystem rerun after resume")
}

func TestBeforeFailureKeepsRunningApp(t *testing.T) {
	root := t.TempDir()
	runs := filepath.Join(root, "runs.txt")
	beforeRuns := filepath.Join(root, "before.txt")
	before := writeScript(t, root, "before.sh", "echo before-run >> before.txt\nif [ -f fail ]; then exit 1; fi\n")
	run := writeScript(t, root, "run.sh", "echo run >> runs.txt\ntrap 'exit 0' TERM\nwhile :; do sleep 1; done\n")
	gp := startGust(t, root, "-e", run, "--e.before", before)
	waitFor(t, 5*time.Second, func() bool { return readCount(runs) == 1 }, "initial run")
	waitFor(t, 5*time.Second, func() bool { return readCount(beforeRuns) == 1 }, "initial before run")
	waitFor(t, 5*time.Second, func() bool {
		return socketRequest(t, root, map[string]string{"action": "status"})["state"] == "running"
	}, "running after initial start")

	statusBefore := socketRequest(t, root, map[string]string{"action": "status"})
	pidBefore := int(statusBefore["pid"].(float64))

	// Trigger a rerun whose before step fails.
	if err := os.WriteFile(filepath.Join(root, "fail"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 8*time.Second, func() bool { return readCount(beforeRuns) >= 2 }, "before rerun")
	time.Sleep(700 * time.Millisecond)

	if got := readCount(runs); got != 1 {
		t.Fatalf("app restarted despite before failure: runs=%d; logs:\n%s", got, gp.out.String())
	}
	status := socketRequest(t, root, map[string]string{"action": "status"})
	if status["state"] != "running" || int(status["pid"].(float64)) != pidBefore {
		t.Fatalf("status = %#v, want running pid %d; logs:\n%s", status, pidBefore, gp.out.String())
	}
	logsResp := socketRequest(t, root, map[string]string{"action": "logs"})
	if logsResp["phase"] != "before" || logsResp["command"] != before {
		t.Fatalf("logs = %#v, want phase before command %s; logs:\n%s", logsResp, before, gp.out.String())
	}
}

func ctlCommand(t *testing.T, root string, args ...string) (string, int) {
	t.Helper()
	path, err := socket.Path(root)
	if err != nil {
		t.Fatal(err)
	}
	full := append([]string{"ctl", "-S", path}, args...)
	cmd := exec.Command(gustBin, full...)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err == nil {
		return string(out), 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return string(out), exitErr.ExitCode()
	}
	t.Fatalf("run gust ctl %v: %v; output:\n%s", args, err, out)
	return "", -1
}

func readBrowserMessage(t *testing.T, url string) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "test done")
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var msg map[string]any
		if err := json.Unmarshal(data, &msg); err != nil {
			t.Fatal(err)
		}
		if msg["type"] != "boot" {
			return msg
		}
		if msg["bootId"] == "" {
			t.Fatalf("missing proxy boot ID: %#v", msg)
		}
	}
}

func waitHTTP(t *testing.T, url, want string, timeout time.Duration) string {
	t.Helper()
	client := &http.Client{Timeout: timeout + time.Second}
	var last string
	waitFor(t, timeout, func() bool {
		resp, err := client.Get(url)
		if err != nil {
			last = err.Error()
			return false
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		last = string(data)
		return resp.StatusCode == http.StatusOK && strings.Contains(last, want)
	}, "HTTP "+url+" containing "+want+"; last="+last)
	return last
}

func writeHTTPServer(t *testing.T, root string, delay time.Duration, body string) string {
	t.Helper()
	src := fmt.Sprintf(`package main

import (
	"fmt"
	"net/http"
	"os"
	"time"
)

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		panic("missing PORT")
	}
	delay, _ := time.ParseDuration(%q)
	time.Sleep(delay)
	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") })
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if %q != "" && %q[0] == '<' {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
		} else {
			w.Header().Set("Content-Type", "text/plain")
		}
		fmt.Fprint(w, %q)
	})
	if err := http.ListenAndServe("127.0.0.1:"+port, nil); err != nil {
		panic(err)
	}
}
`, delay.String(), body, body, body)
	name := "server.go"
	if err := os.WriteFile(filepath.Join(root, name), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return name
}

var _ = context.Background
