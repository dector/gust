package cli

import (
	"bytes"
	"fmt"
	"maps"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dector/nettw"
)

func TestLaunchFlagsExplicitValues(t *testing.T) {
	t.Setenv("GUST_COMMENT_ANCHOR_V2", "0")
	t.Setenv("GUST_COMMENT_ANCHOR_HINTS", "0")
	got, err := LaunchFlags([]string{
		"-e", "  setup, one  ", "--e.before=prepare", "-v", "-e=run",
		"--e.before", "prepare again", "--e.after", "notify",
		"--exclude", "./one/../two", "--exclude", "three",
		"--exclude.glob", "./assets/*.tmp", "--exclude.glob", "*.bak",
		"--optin", "comments", "--optin=sounds", "--optin", "comments",
		"-p", "8080", "-p=?:?", "-h=/health", "--sleep=60s",
		"--green-blue=1", "--green-blue.timeout=1000ms", "-v=0",
		"--legacy-comment-anchors=false",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"e": {"  setup, one  ", "run"}, "e.before": {"prepare", "prepare again"}, "e.after": {"notify"},
		"exclude": {"./one/../two", "three"}, "exclude.glob": {"./assets/*.tmp", "*.bak"},
		"optin": {"comments", "sounds", "comments"},
		"p":     {"?:?"}, "h": {"/health"}, "sleep": {"1m0s"}, "green-blue": {"true"},
		"green-blue.timeout": {"1s"}, "v": {"false"}, "legacy-comment-anchors": {"false"},
	}
	if !maps.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Fatalf("LaunchFlags = %#v, want %#v", got, want)
	}
}

func TestLaunchFlagsPreservesPortSpec(t *testing.T) {
	for _, spec := range []string{"?", "?:", "?:?", "?:05000", "+8080:?", "8080:", ""} {
		t.Run(spec, func(t *testing.T) {
			got, err := LaunchFlags([]string{"-e", "run", "-p", spec})
			if err != nil || !slices.Equal(got["p"], []string{spec}) {
				t.Fatalf("LaunchFlags -p %q = %v, %v", spec, got, err)
			}
		})
	}
}

func TestLaunchFlagsTailscaleProxyWithoutPort(t *testing.T) {
	t.Setenv("PORT", "invalid")
	got, err := LaunchFlags([]string{
		"-e", "run", "-TT", "-T=false", "--sleep=1m", "-h=/health", "--green-blue",
		"--optin=dev", "--optin=comments",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["p"]; ok {
		t.Fatalf("LaunchFlags unexpectedly added p: %v", got)
	}
	if !slices.Equal(got["T"], []string{"false"}) || !slices.Equal(got["TT"], []string{"true"}) {
		t.Fatalf("LaunchFlags did not preserve T and TT: %v", got)
	}
}

func TestLaunchFlagsValidation(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "missing required -e"},
		{[]string{"-e", "run", "-e="}, "non-empty command"},
		{[]string{"-e", "run", "extra"}, "unexpected argument"},
		{[]string{"-e", "run", "--unknown"}, "flag provided but not defined"},
		{[]string{"-e", "run", "--e.after= "}, "non-empty command"},
		{[]string{"-e", "run", "--exclude=/tmp"}, "must be relative"},
		{[]string{"-e", "run", "--exclude.glob=["}, "invalid syntax"},
		{[]string{"-e", "run", "--optin=unknown"}, "unknown --optin"},
		{[]string{"-e", "run", "--optin=dev", "-TT"}, "requires --optin comments"},
		{[]string{"-e", "run", "-p=8080:08080"}, "proxy port must differ"},
		{[]string{"-e", "run", "-p=?:65536"}, "invalid proxy port"},
		{[]string{"-e", "run", "-p=:?"}, "invalid app port"},
		{[]string{"-e", "run", "-T"}, "-T requires -p"},
		{[]string{"-e", "run", "-h=/health", "-TT=false"}, "-h requires -p"},
		{[]string{"-e", "run", "-h=health", "-TT"}, "starting with /"},
		{[]string{"-e", "run", "--sleep=0s", "-TT"}, "requires a positive duration"},
		{[]string{"-e", "run", "--sleep=1m", "-TT", "-p=?:"}, "requires a proxy port"},
		{[]string{"-e", "run", "--green-blue", "-TT"}, "and a health endpoint"},
		{[]string{"-e", "run", "--green-blue.timeout=1s"}, "requires --green-blue"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			got, err := LaunchFlags(tc.args)
			if got != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("LaunchFlags(%q) = %v, %v; want nil and error containing %q", tc.args, got, err, tc.want)
			}
		})
	}
}

func TestParseRequiredExec(t *testing.T) {
	var out bytes.Buffer
	_, err := ParseWithOutput(nil, &out)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "missing required -e") {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out.String(), "Usage: gust") {
		t.Fatalf("expected usage output, got %q", out.String())
	}
}

func TestParseInfoFromEnvironment(t *testing.T) {
	t.Setenv("GUST_INFO", "1")
	cfg, err := ParseWithOutput([]string{"-e", "run"}, nil)
	if err != nil {
		t.Fatalf("ParseWithOutput returned error: %v", err)
	}
	if !cfg.Info {
		t.Fatal("Info = false, want true")
	}
}

func TestParseMinimal(t *testing.T) {
	var out bytes.Buffer
	cfg, err := ParseWithOutput([]string{"-e", "go test ./..."}, &out)
	if err != nil {
		t.Fatalf("ParseWithOutput returned error: %v", err)
	}
	if cfg.Exec != "go test ./..." {
		t.Fatalf("Exec = %q", cfg.Exec)
	}
	if cfg.HasAppPort || cfg.AppPort != 0 || cfg.ProxyEnabled || cfg.ProxyPort != 0 {
		t.Fatalf("unexpected port config: %+v", cfg)
	}
	if cfg.Root == "" || !filepath.IsAbs(cfg.Root) {
		t.Fatalf("Root = %q, want absolute path", cfg.Root)
	}
	if out.Len() != 0 {
		t.Fatalf("unexpected output: %q", out.String())
	}
}

func TestParseRepeatedExec(t *testing.T) {
	setup := []string{"  false; true # setup  ", "printf '%s' \"$PORT\""}
	const app = "exec ./app"
	cfg, err := ParseWithOutput([]string{"-e", setup[0], "-v", "-e=" + setup[1], "-e", app}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.ExecSetup, setup) || cfg.Exec != app {
		t.Fatalf("exec setup = %q, app = %q; want %q then %q", cfg.ExecSetup, cfg.Exec, setup, app)
	}
	for _, args := range [][]string{{"-e", " ", "-e", app}, {"-e", app, "-e="}} {
		if _, err := ParseWithOutput(args, nil); err == nil {
			t.Fatalf("ParseWithOutput(%q) accepted a blank command", args)
		}
	}
}

func TestParseCommentsOptIn(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{args: []string{"-e", "run"}},
		{args: []string{"-e", "run", "--optin", "comments"}, want: true},
		{args: []string{"-e", "run", "--optin=comments", "--optin", "comments"}, want: true},
	} {
		cfg, err := ParseWithOutput(tc.args, nil)
		if err != nil || cfg.CommentsEnabled != tc.want {
			t.Fatalf("ParseWithOutput(%v) = comments %v, err %v; want %v", tc.args, cfg.CommentsEnabled, err, tc.want)
		}
	}
	for _, value := range []string{"", "unknown"} {
		_, err := ParseWithOutput([]string{"-e", "run", "--optin", value}, nil)
		if err == nil {
			t.Fatalf("--optin %q should fail", value)
		}
	}
}

func TestParseSoundsOptIn(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{args: []string{"-e", "run"}},
		{args: []string{"-e", "run", "--optin", "sounds"}, want: true},
		{args: []string{"-e", "run", "--optin=comments", "--optin", "sounds"}, want: true},
	} {
		cfg, err := ParseWithOutput(tc.args, nil)
		if err != nil || cfg.SoundsEnabled != tc.want {
			t.Fatalf("ParseWithOutput(%v) = sounds %v, err %v; want %v", tc.args, cfg.SoundsEnabled, err, tc.want)
		}
	}
}

func TestParseLegacyCommentAnchors(t *testing.T) {
	// Value-based comment anchors are the default.
	cfg, err := ParseWithOutput([]string{"-e", "run"}, nil)
	if err != nil || cfg.CommentAnchorsLegacy {
		t.Fatalf("default comment anchors legacy=%v err=%v; want false", cfg.CommentAnchorsLegacy, err)
	}
	cfg, err = ParseWithOutput([]string{"-e", "run", "--legacy-comment-anchors"}, nil)
	if err != nil || !cfg.CommentAnchorsLegacy {
		t.Fatalf("--legacy-comment-anchors legacy=%v err=%v; want true", cfg.CommentAnchorsLegacy, err)
	}

	t.Setenv("GUST_COMMENT_ANCHOR_V2", "0")
	cfg, err = ParseWithOutput([]string{"-e", "run"}, nil)
	if err != nil || !cfg.CommentAnchorsLegacy {
		t.Fatalf("GUST_COMMENT_ANCHOR_V2=0 legacy=%v err=%v; want true", cfg.CommentAnchorsLegacy, err)
	}
	cfg, err = ParseWithOutput([]string{"-e", "run", "--legacy-comment-anchors=false"}, nil)
	if err != nil || cfg.CommentAnchorsLegacy {
		t.Fatalf("explicit flag overrides env legacy=%v err=%v; want false", cfg.CommentAnchorsLegacy, err)
	}

	t.Setenv("GUST_COMMENT_ANCHOR_V2", "1")
	cfg, err = ParseWithOutput([]string{"-e", "run"}, nil)
	if err != nil || cfg.CommentAnchorsLegacy {
		t.Fatalf("GUST_COMMENT_ANCHOR_V2=1 legacy=%v err=%v; want false", cfg.CommentAnchorsLegacy, err)
	}
}

func TestParseLegacyCommentText(t *testing.T) {
	// Hint-based matching is the default on top of value-based anchors.
	cfg, err := ParseWithOutput([]string{"-e", "run"}, nil)
	if err != nil || cfg.CommentAnchorsTextLegacy {
		t.Fatalf("default comment text legacy=%v err=%v; want false", cfg.CommentAnchorsTextLegacy, err)
	}
	cfg, err = ParseWithOutput([]string{"-e", "run", "--legacy-comment-text"}, nil)
	if err != nil || !cfg.CommentAnchorsTextLegacy {
		t.Fatalf("--legacy-comment-text legacy=%v err=%v; want true", cfg.CommentAnchorsTextLegacy, err)
	}

	t.Setenv("GUST_COMMENT_ANCHOR_HINTS", "0")
	cfg, err = ParseWithOutput([]string{"-e", "run"}, nil)
	if err != nil || !cfg.CommentAnchorsTextLegacy {
		t.Fatalf("GUST_COMMENT_ANCHOR_HINTS=0 legacy=%v err=%v; want true", cfg.CommentAnchorsTextLegacy, err)
	}
	cfg, err = ParseWithOutput([]string{"-e", "run", "--legacy-comment-text=false"}, nil)
	if err != nil || cfg.CommentAnchorsTextLegacy {
		t.Fatalf("explicit flag overrides env legacy=%v err=%v; want false", cfg.CommentAnchorsTextLegacy, err)
	}

	t.Setenv("GUST_COMMENT_ANCHOR_HINTS", "1")
	cfg, err = ParseWithOutput([]string{"-e", "run"}, nil)
	if err != nil || cfg.CommentAnchorsTextLegacy {
		t.Fatalf("GUST_COMMENT_ANCHOR_HINTS=1 legacy=%v err=%v; want false", cfg.CommentAnchorsTextLegacy, err)
	}
}

func TestParseDevOptIn(t *testing.T) {
	for _, args := range [][]string{
		{"-e", "run", "--optin", "dev", "-p", "8000:8001"},
		{"-e", "run", "--optin", "dev", "--optin", "comments"},
	} {
		if _, err := ParseWithOutput(args, nil); err == nil {
			t.Fatalf("expected invalid dev opt-in combination: %v", args)
		}
	}
	cfg, err := ParseWithOutput([]string{"-e", "run", "--optin", "dev", "--optin", "comments", "-p", "8000:8001", "-T"}, nil)
	if err != nil || !cfg.SelfDev || !cfg.Tailscale {
		t.Fatalf("dev opt-in with Tailscale: cfg=%+v err=%v", cfg, err)
	}
	var out bytes.Buffer
	_, err = ParseWithOutput([]string{"-e", "run", "--self-dev"}, &out)
	if err == nil || !strings.Contains(err.Error(), "flag provided but not defined") {
		t.Fatalf("legacy --self-dev should be rejected, got %v", err)
	}
}

func TestParseAppPort(t *testing.T) {
	cfg, err := ParseWithOutput([]string{"-e", "run", "-p", "8080"}, nil)
	if err != nil {
		t.Fatalf("ParseWithOutput returned error: %v", err)
	}
	if !cfg.HasAppPort || cfg.AppPort != 8080 {
		t.Fatalf("unexpected app port config: %+v", cfg)
	}
	if cfg.ProxyEnabled || cfg.ProxyPort != 0 {
		t.Fatalf("unexpected proxy config: %+v", cfg)
	}
}

func TestParseProxyPorts(t *testing.T) {
	cfg, err := ParseWithOutput([]string{"-e", "run", "-p", "8080:5000"}, nil)
	if err != nil {
		t.Fatalf("ParseWithOutput returned error: %v", err)
	}
	if !cfg.HasAppPort || cfg.AppPort != 8080 || !cfg.ProxyEnabled || cfg.ProxyPort != 5000 {
		t.Fatalf("unexpected port config: %+v", cfg)
	}
}

func TestParseTailscalePortEnv(t *testing.T) {
	for _, port := range []string{"8080", "12345"} {
		t.Run(port, func(t *testing.T) {
			t.Setenv("PORT", port)
			cfg, err := ParseWithOutput([]string{"-e", "run", "-TT"}, nil)
			if err != nil || !cfg.Tailscale || !cfg.HasAppPort || !cfg.ProxyEnabled || fmt.Sprint(cfg.AppPort) != port || cfg.ProxyPort == 0 || cfg.ProxyPort == cfg.AppPort {
				t.Fatalf("-TT with PORT=%s config = %+v, err %v", port, cfg, err)
			}
		})
	}
	for _, port := range []string{"invalid", "0", "65536", "?", "8080:5000"} {
		t.Run(port, func(t *testing.T) {
			t.Setenv("PORT", port)
			if _, err := ParseWithOutput([]string{"-e", "run", "-TT"}, nil); err == nil || !strings.Contains(err.Error(), "invalid PORT") {
				t.Fatalf("invalid PORT=%s error = %v", port, err)
			}
			cfg, err := ParseWithOutput([]string{"-e", "run", "-TT", "-p", "8080:5000"}, nil)
			if err != nil || cfg.AppPort != 8080 || cfg.ProxyPort != 5000 {
				t.Fatalf("explicit -p should override PORT: config = %+v, err %v", cfg, err)
			}
		})
	}
}

func TestParseTailscale(t *testing.T) {
	t.Setenv("PORT", "")
	cfg, err := ParseWithOutput([]string{"-e", "run", "-TT"}, nil)
	if err != nil || !cfg.Tailscale || !cfg.HasAppPort || !cfg.ProxyEnabled || cfg.AppPort == 0 || cfg.ProxyPort == 0 {
		t.Fatalf("-TT config = %+v, err %v", cfg, err)
	}

	cfg, err = ParseWithOutput([]string{"-e", "run", "-TT", "-p", "8080"}, nil)
	if err != nil || !cfg.Tailscale || cfg.AppPort != 8080 || cfg.ProxyEnabled {
		t.Fatalf("-TT with -p config = %+v, err %v", cfg, err)
	}

	for _, args := range [][]string{
		{"-e", "run", "-p", "8080", "-T"},
		{"-e", "run", "-p", "8080:5000", "-h", "/health", "-T"},
	} {
		cfg, err := ParseWithOutput(args, nil)
		if err != nil || !cfg.Tailscale || cfg.AppPort != 8080 {
			t.Fatalf("ParseWithOutput(%v) = %+v, %v", args, cfg, err)
		}
	}
	var out bytes.Buffer
	_, err = ParseWithOutput([]string{"-e", "run", "-T"}, &out)
	if err == nil || !strings.Contains(err.Error(), "-T requires -p") {
		t.Fatalf("missing port error = %v", err)
	}
	if !strings.Contains(out.String(), "-T") {
		t.Fatalf("usage missing -T: %q", out.String())
	}
	_, err = ParseWithOutput([]string{"-e", "run", "-T=true", "-p", "8080"}, nil)
	if err != nil {
		t.Fatalf("bool flag rejected: %v", err)
	}
}

func TestParseHealthRequiresAppPort(t *testing.T) {
	var out bytes.Buffer
	_, err := ParseWithOutput([]string{"-e", "run", "-h", "/health"}, &out)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "-h requires -p") {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out.String(), "Usage: gust") {
		t.Fatalf("expected usage output, got %q", out.String())
	}
}

func TestParseHealthWithAppPort(t *testing.T) {
	cfg, err := ParseWithOutput([]string{"-e", "run", "-p", "8080", "-h", "/health"}, nil)
	if err != nil {
		t.Fatalf("ParseWithOutput returned error: %v", err)
	}
	if cfg.HealthPath != "/health" {
		t.Fatalf("HealthPath = %q", cfg.HealthPath)
	}
}

func TestParseHealthRequiresAbsolutePath(t *testing.T) {
	var out bytes.Buffer
	_, err := ParseWithOutput([]string{"-e", "run", "-p", "8080", "-h", "health"}, &out)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "starting with /") {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out.String(), "Usage: gust") {
		t.Fatalf("expected usage output, got %q", out.String())
	}
}

func TestParseVerboseAndRepeatableExcludes(t *testing.T) {
	cfg, err := ParseWithOutput([]string{
		"-e", "run",
		"--exclude", "frontend/../frontend/node_modules",
		"--exclude", "tmp/cache",
		"--exclude.glob", "*_templ.go",
		"--exclude.glob", "assets/*.tmp",
		"-v",
	}, nil)
	if err != nil {
		t.Fatalf("ParseWithOutput returned error: %v", err)
	}
	if !cfg.Verbose {
		t.Fatal("Verbose = false")
	}
	want := []string{"frontend/node_modules", "tmp/cache"}
	if len(cfg.Excludes) != len(want) {
		t.Fatalf("Excludes = %#v", cfg.Excludes)
	}
	for i := range want {
		if cfg.Excludes[i] != want[i] {
			t.Fatalf("Excludes = %#v, want %#v", cfg.Excludes, want)
		}
	}
	wantGlobs := []string{"*_templ.go", "assets/*.tmp"}
	if len(cfg.ExcludeGlobs) != len(wantGlobs) {
		t.Fatalf("ExcludeGlobs = %#v", cfg.ExcludeGlobs)
	}
	for i := range wantGlobs {
		if cfg.ExcludeGlobs[i] != wantGlobs[i] {
			t.Fatalf("ExcludeGlobs = %#v, want %#v", cfg.ExcludeGlobs, wantGlobs)
		}
	}
}

func TestParseBeforeAndAfter(t *testing.T) {
	cfg, err := ParseWithOutput([]string{
		"-e", "run",
		"--e.before", "templ generate",
		"--e.before", "sqlc generate",
		"--e.after", "notify",
	}, nil)
	if err != nil {
		t.Fatalf("ParseWithOutput returned error: %v", err)
	}
	wantBefore := []string{"templ generate", "sqlc generate"}
	if len(cfg.Before) != len(wantBefore) {
		t.Fatalf("Before = %#v, want %#v", cfg.Before, wantBefore)
	}
	for i := range wantBefore {
		if cfg.Before[i] != wantBefore[i] {
			t.Fatalf("Before = %#v, want %#v", cfg.Before, wantBefore)
		}
	}
	if len(cfg.After) != 1 || cfg.After[0] != "notify" {
		t.Fatalf("After = %#v, want [notify]", cfg.After)
	}
}

func TestParseRejectsEmptyTaskCommand(t *testing.T) {
	for _, flagName := range []string{"--e.before", "--e.after"} {
		t.Run(flagName, func(t *testing.T) {
			var out bytes.Buffer
			_, err := ParseWithOutput([]string{"-e", "run", flagName, "   "}, &out)
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(out.String(), "Usage: gust") {
				t.Fatalf("expected usage output, got %q", out.String())
			}
		})
	}
}

func TestParseUsageShowsTaskFlags(t *testing.T) {
	var out bytes.Buffer
	_, _ = ParseWithOutput(nil, &out)
	usage := out.String()
	for _, want := range []string{
		"-e <cmd>", "--e.before", "--e.after", "-p <port>", "-h <path>", "-T", "-TT",
		"--exclude <path>", "--exclude.glob <glob>", "--optin <feature>", "comments:", "sounds:", "dev:", "-v",
	} {
		if !strings.Contains(usage, want) {
			t.Errorf("usage does not document %q: %q", want, usage)
		}
	}
	if strings.Contains(usage, "--self-dev") {
		t.Errorf("usage still documents removed --self-dev flag: %q", usage)
	}
}

func TestParseRejectsUnexpectedArg(t *testing.T) {
	var out bytes.Buffer
	_, err := ParseWithOutput([]string{"-e", "run", "extra"}, &out)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "unexpected argument") {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out.String(), "Usage: gust") {
		t.Fatalf("expected usage output, got %q", out.String())
	}
}

func TestStablePorts(t *testing.T) {
	root := t.TempDir()
	app, proxy, enabled, err := parsePortSpec(root, "?:?")
	if err != nil || !enabled || app == proxy {
		t.Fatalf("ports = %d:%d, enabled = %v, err = %v", app, proxy, enabled, err)
	}
	for range 3 {
		nextApp, nextProxy, _, err := parsePortSpec(root, "?:?")
		if err != nil || nextApp != app || nextProxy != proxy {
			t.Fatalf("ports changed: %d:%d, err = %v; want %d:%d", nextApp, nextProxy, err, app, proxy)
		}
	}
	first, err := nettw.ParsePortOrPickAnother("?", nettw.WithIgnoreInvalidPort(true),
		nettw.WithSeed(root+"\x00app"), nettw.WithPortRange(firstLocalPort, firstLocalPort+localPortCount-1))
	if err != nil || app != first.Int {
		t.Fatalf("app port %d does not match nettw seed: %+v, %v", app, first, err)
	}
	other := t.TempDir()
	otherApp, otherProxy, _, err := parsePortSpec(other, "?:?")
	if err != nil || (app == otherApp && proxy == otherProxy) {
		t.Fatalf("different paths have the same ports: %d:%d and %d:%d, err = %v", app, proxy, otherApp, otherProxy, err)
	}
}

func TestStablePortsProbeConflicts(t *testing.T) {
	root := t.TempDir()
	first, err := stablePort(root, "app", 0)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", first))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	app, _, _, err := parsePortSpec(root, "?")
	if err != nil || app == first || app < firstLocalPort || app >= firstLocalPort+localPortCount {
		t.Fatalf("occupied port probe = %d, err = %v", app, err)
	}
	again, _, _, err := parsePortSpec(root, "?")
	if err != nil || again != app {
		t.Fatalf("occupied port probe changed: %d -> %d, err = %v", app, again, err)
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	app, _, _, err = parsePortSpec(root, "?")
	if err != nil || app != first {
		t.Fatalf("recovered candidate = %d, err = %v", app, err)
	}
}

func TestRandomAppAvoidsFixedProxy(t *testing.T) {
	root := t.TempDir()
	proxy, err := stablePort(root, "app", 0)
	if err != nil {
		t.Fatal(err)
	}
	app, gotProxy, _, err := parsePortSpec(root, fmt.Sprintf("?:%d", proxy))
	if err != nil || app == proxy || gotProxy != proxy {
		t.Fatalf("ports = %d:%d, err = %v", app, gotProxy, err)
	}
	again, _, _, err := parsePortSpec(root, fmt.Sprintf("?:%d", proxy))
	if err != nil || again != app {
		t.Fatalf("ports changed: %d -> %d, err = %v", app, again, err)
	}
}

func TestParseRandomPorts(t *testing.T) {
	for _, tt := range []struct {
		spec       string
		proxy      bool
		fixedApp   int
		fixedProxy int
	}{
		{spec: "?"},
		{spec: "?:?", proxy: true},
		{spec: "?:", proxy: false},
		{spec: "8080:?", proxy: true, fixedApp: 8080},
		{spec: "?:5000", proxy: true, fixedProxy: 5000},
		{spec: "8080:", fixedApp: 8080},
	} {
		t.Run(tt.spec, func(t *testing.T) {
			cfg, err := ParseWithOutput([]string{"-e", "run", "-p", tt.spec, "-T", "-h", "/health"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !cfg.HasAppPort || cfg.AppPort < 1 || cfg.AppPort > 65535 || cfg.ProxyEnabled != tt.proxy {
				t.Fatalf("unexpected ports: %+v", cfg)
			}
			if tt.fixedApp != 0 && cfg.AppPort != tt.fixedApp {
				t.Fatalf("app port = %d, want %d", cfg.AppPort, tt.fixedApp)
			}
			if tt.proxy {
				if cfg.ProxyPort < 1 || cfg.ProxyPort > 65535 || cfg.ProxyPort == cfg.AppPort {
					t.Fatalf("invalid proxy port: %+v", cfg)
				}
			} else if cfg.ProxyPort != 0 {
				t.Fatalf("unexpected proxy port: %d", cfg.ProxyPort)
			}
			if tt.fixedProxy != 0 && cfg.ProxyPort != tt.fixedProxy {
				t.Fatalf("proxy port = %d, want %d", cfg.ProxyPort, tt.fixedProxy)
			}
		})
	}
}

func TestParsePortValidation(t *testing.T) {
	tests := []struct {
		name string
		port string
	}{
		{name: "zero", port: "0"},
		{name: "too high", port: "65536"},
		{name: "not number", port: "abc"},
		{name: "missing app", port: ":5000"},
		{name: "unknown app for proxy", port: ":?"},
		{name: "too many parts", port: "8080:5000:1"},
		{name: "same ports", port: "8080:8080"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			_, err := ParseWithOutput([]string{"-e", "run", "-p", tt.port}, &out)
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(out.String(), "Usage: gust") {
				t.Fatalf("expected usage output, got %q", out.String())
			}
		})
	}
}

func TestParseExcludeValidation(t *testing.T) {
	tests := []struct {
		name    string
		exclude string
	}{
		{name: "empty", exclude: ""},
		{name: "absolute", exclude: "/tmp/cache"},
		{name: "root", exclude: "."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			_, err := ParseWithOutput([]string{"-e", "run", "--exclude", tt.exclude}, &out)
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(out.String(), "Usage: gust") {
				t.Fatalf("expected usage output, got %q", out.String())
			}
		})
	}
}

func TestParseExcludeGlobValidation(t *testing.T) {
	tests := []struct {
		name string
		glob string
	}{
		{name: "empty", glob: ""},
		{name: "absolute", glob: "/tmp/*.go"},
		{name: "root", glob: "."},
		{name: "invalid", glob: "["},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			_, err := ParseWithOutput([]string{"-e", "run", "--exclude.glob", tt.glob}, &out)
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(out.String(), "Usage: gust") {
				t.Fatalf("expected usage output, got %q", out.String())
			}
		})
	}
}
