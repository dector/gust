package spec

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLaunchRoundTrip(t *testing.T) {
	args := []string{
		"-e", "echo 'hi' # literal comment", "-e", "uv run server.py",
		"--e.before", "test -f server.py", "--e.before", "echo before",
		"--e.after", "echo after", "--e.after", "printf '\\n'",
		"-p", "?:?", "-h", "/health", "--sleep", "15m", "--green-blue", "--green-blue.timeout", "15s", "-T",
		"--exclude", ".venv", "--exclude", "cache", "--exclude.glob", "*.swp", "--exclude.glob", "*~",
		"--optin", "comments", "--optin", "sounds", "--optin", "dev",
		"--legacy-comment-anchors=false", "--legacy-comment-text", "-v",
	}
	kdl, err := importArgs(args)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`ports app="auto" proxy="auto"`, `exclude {`, `glob "*.swp"`, `legacy-comment-anchors #false`, `exec "echo 'hi' # literal comment"`} {
		if !strings.Contains(kdl, want) {
			t.Errorf("missing %q in:\n%s", want, kdl)
		}
	}
	got, err := exportArgs(kdl)
	if err != nil {
		t.Fatalf("%v\n%s", err, kdl)
	}
	wf, _ := launchFlags(args)
	gf, err := launchFlags(got)
	if err != nil || !reflect.DeepEqual(gf, wf) {
		t.Fatalf("round trip = %#v, %v; want %#v", gf, err, wf)
	}
}

func TestPortsRoundTrip(t *testing.T) {
	t.Setenv("PORT", "invalid")
	for _, tc := range []struct {
		flags []string
		kdl   string
	}{
		{[]string{"-TT"}, `tailscale "auto-proxy"`},
		{[]string{"-TT", "-p", "?:"}, `ports app="auto" proxy="off"`},
		{[]string{"-p", "?"}, `ports app="auto"`},
		{[]string{"-p", "8080:5000"}, `ports app=8080 proxy=5000`},
	} {
		kdl, err := importArgs(append([]string{"-e", "app"}, tc.flags...))
		if err != nil || !strings.Contains(kdl, tc.kdl) {
			t.Fatalf("import %v = %q, %v", tc.flags, kdl, err)
		}
		got, err := exportArgs(kdl)
		if err != nil {
			t.Fatal(err)
		}
		wantFlags, _ := launchFlags(append([]string{"-e", "app"}, tc.flags...))
		gotFlags, _ := launchFlags(got)
		if !reflect.DeepEqual(wantFlags, gotFlags) {
			t.Fatalf("round trip %v = %v", tc.flags, got)
		}
	}
}

func TestSequentialBlocks(t *testing.T) {
	input := `gust version=1 {
    run {
        commands {
            exec "first"
            exec parallel=#false {
                sh #"second \ literal"#
                sh #"""
                    third
                    fourth
                    """#
            }
            exec { sh "last"; }
        }
    }
}`
	args, err := exportArgs(input)
	want := []string{"-e", "first", "-e", `second \ literal`, "-e", "third\nfourth", "-e", "last"}
	if err != nil || !reflect.DeepEqual(args, want) {
		t.Fatalf("export = %#v, %v; want %#v", args, err, want)
	}
	kdl, err := importArgs(args)
	if err != nil || strings.Contains(kdl, "parallel") || strings.Count(kdl, "exec \"") != 4 {
		t.Fatalf("import = %q, %v", kdl, err)
	}
}

func TestRejectInvalidSpecs(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{`gust version=2 { run { commands { exec "x"; } } }`, "version=1"},
		{`gust version=1 { ctl { status; } }`, "only launch specs"},
		{`gust version=1 { run { commands { exec parallel=#true { sh "x"; } } } }`, "parallel exec is not supported"},
		{`gust version=1 { run { commands { exec "x"; }
 sleep "15m"; } }`, "requires a proxy"},
		{`gust version=1 { run { commands { exec "x"; }
 typo #true; } }`, "unknown run field"},
		{`gust version=1 { run { commands { exec "x"; }
 ports app=8000 app=8001; } }`, "duplicate ports app"},
		{`gust version=1 { run { commands { exec "\u{0}"; } } }`, "cannot contain NUL"},
		{`gust version=1 { run { commands { exec #true; } } }`, "expects one string"},
	} {
		_, err := exportArgs(tc.input)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("export %s: %v; want %q", tc.input, err, tc.want)
		}
	}
}

func TestShellCommandPreservesArguments(t *testing.T) {
	args := []string{"-e", "printf '$HOME'; `a` \"b\"\n# comment\r\t\x01\u202e \u2028😀", "-e", "-leading", "--exclude.glob", "*.swp", "-p", "?:?"}
	kdl, err := importArgs(args)
	if err != nil {
		t.Fatal(err)
	}
	argv, err := exportArgs(kdl)
	if err != nil {
		t.Fatal(err)
	}
	// Let /bin/sh tokenize the printed command; a function captures the argv
	// instead of executing Gust or any of the snippets.
	out, err := exec.Command("/bin/sh", "-c", "gust() { printf '%s\\0' \"$@\"; }\n"+shellCommand(argv)).Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"); !reflect.DeepEqual(got, argv) {
		t.Fatalf("shell argv = %#v; want %#v", got, argv)
	}
	wantFlags, _ := launchFlags(args)
	gotFlags, _ := launchFlags(argv)
	if !reflect.DeepEqual(wantFlags, gotFlags) {
		t.Fatalf("KDL round trip = %#v; want %#v", gotFlags, wantFlags)
	}
}

func TestRun(t *testing.T) {
	var stdout, stderr bytes.Buffer
	call := func(args []string, input string, wantCode int, wantOut, wantErr string) {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		if code := Run(args, strings.NewReader(input), &stdout, &stderr); code != wantCode ||
			!strings.Contains(stdout.String(), wantOut) || !strings.Contains(stderr.String(), wantErr) ||
			(code != 0 && stdout.Len() != 0) || (code == 0 && stderr.Len() != 0) {
			t.Fatalf("%v: code %d, stdout %q, stderr %q", args, code, stdout.String(), stderr.String())
		}
	}
	call([]string{"--help"}, "", 0, "gust spec import", "")
	call([]string{"import", "-e", "x"}, "", 2, "", "Usage:")
	call([]string{"import", "--", "ctl", "status"}, "", 2, "", "only Gust launch arguments")
	call([]string{"import", "--", "-e", "not run", "-e", "also not run"}, "", 0, "gust version=1", "")
	input := stdout.String()
	file := filepath.Join(t.TempDir(), "gust.kdl")
	if err := os.WriteFile(file, []byte(input), 0600); err != nil {
		t.Fatal(err)
	}
	call([]string{"export", "-"}, input, 0, "gust -e 'not run' -e 'also not run'\n", "")
	call([]string{"export", file}, "", 0, "gust -e 'not run' -e 'also not run'\n", "")
	call([]string{"export", file + ".missing"}, "", 1, "", "missing")
}
