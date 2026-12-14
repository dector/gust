package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/dector/gust/internal/config"
	"github.com/dector/nettw"
)

// Parse converts command-line arguments into a Gust configuration.
func Parse(args []string) (config.Config, error) {
	return ParseWithOutput(args, os.Stderr)
}

// ParseWithOutput converts command-line arguments into a Gust configuration and
// writes flag errors and usage to out.
func ParseWithOutput(args []string, out io.Writer) (config.Config, error) {
	return parseLaunch(args, out, nil)
}

// LaunchFlags validates launch arguments without consulting the environment,
// working directory, or network. Map keys are explicitly supplied flag names
// without dashes. Repeatable values are raw and ordered; scalars use their final
// parsed value, including explicit false. The -p string is kept verbatim, and
// -TT without -p assumes both port roles for validation without adding a key.
func LaunchFlags(args []string) (map[string][]string, error) {
	values := make(map[string][]string)
	if _, err := parseLaunch(args, io.Discard, values); err != nil {
		return nil, err
	}
	return values, nil
}

// A non-nil values map selects static validation instead of runtime configuration.
func parseLaunch(args []string, out io.Writer, values map[string][]string) (config.Config, error) {
	if out == nil {
		out = io.Discard
	}
	static := values != nil

	var execs repeatableStrings
	var excludes repeatableStrings
	var excludeGlobs repeatableStrings
	var optins repeatableStrings
	var befores repeatableStrings
	var afters repeatableStrings
	var cfg config.Config
	var legacyCommentAnchors, legacyCommentText bool
	if !static {
		cfg.Info = os.Getenv("GUST_INFO") == "1"
		// These environment settings opt out of the default value-based
		// anchors and hint-based text matching, respectively.
		legacyCommentAnchors = envDisabled("GUST_COMMENT_ANCHOR_V2")
		legacyCommentText = envDisabled("GUST_COMMENT_ANCHOR_HINTS")
	}
	var portSpec string
	var tailscale, tailscaleWithProxy bool

	fs := flag.NewFlagSet("gust", flag.ContinueOnError)
	fs.SetOutput(out)
	fs.Var(&execs, "e", "command to execute via /bin/sh -c, repeatable, fail-fast")
	fs.Var(&befores, "e.before", "command to run before each rerun, repeatable")
	fs.Var(&afters, "e.after", "command to run after each start, repeatable")
	fs.StringVar(&portSpec, "p", "", "app port, or app:proxy ports (? selects a free port)")
	fs.StringVar(&cfg.HealthPath, "h", "", "health endpoint path")
	fs.DurationVar(&cfg.SleepAfter, "sleep", 0, "stop the app after this much proxy inactivity")
	fs.BoolVar(&cfg.GreenBlue, "green-blue", false, "use experimental green-blue restarts")
	fs.DurationVar(&cfg.DrainTimeout, "green-blue.timeout", config.GreenBlueTimeout, "maximum time to drain old requests")
	fs.BoolVar(&tailscale, "T", false, "expose app port via Tailscale Serve")
	fs.BoolVar(&tailscaleWithProxy, "TT", false, "expose proxy port via Tailscale Serve (defaults to -p PORT:?, or ?:?)")
	fs.BoolVar(&cfg.NoWatch, "no-watch", false, "disable filesystem watching")
	fs.BoolVar(&cfg.NoCtl, "no-ctl", false, "disable the local control socket")
	fs.Var(&excludes, "exclude", "path exclude, repeatable")
	fs.Var(&excludeGlobs, "exclude.glob", "glob exclude, repeatable")
	fs.Var(&optins, "optin", "opt-in feature, repeatable (comments, sounds, dev)")
	fs.BoolVar(&cfg.CommentAnchorsLegacy, "legacy-comment-anchors", legacyCommentAnchors, "disable value-based comment anchors")
	fs.BoolVar(&cfg.CommentAnchorsTextLegacy, "legacy-comment-text", legacyCommentText, "keep broad partial-text comment matching")
	fs.BoolVar(&cfg.Verbose, "v", false, "enable verbose Gust logs")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), usageText)
	}

	if err := fs.Parse(args); err != nil {
		return config.Config{}, err
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return config.Config{}, fmt.Errorf("unexpected argument: %s", fs.Arg(0))
	}
	if len(execs) == 0 || (len(execs) == 1 && strings.TrimSpace(execs[0]) == "") {
		fs.Usage()
		return config.Config{}, errors.New("missing required -e")
	}
	commands, err := cleanCommands(execs, "-e")
	if err != nil {
		fs.Usage()
		return config.Config{}, err
	}
	cfg.ExecSetup, cfg.Exec = commands[:len(commands)-1], commands[len(commands)-1]

	for _, value := range optins {
		if strings.TrimSpace(value) == "" {
			fs.Usage()
			return config.Config{}, errors.New("--optin requires a non-empty value")
		}
		switch value {
		case "comments":
			cfg.CommentsEnabled = true
		case "sounds":
			cfg.SoundsEnabled = true
		case "dev":
			cfg.SelfDev = true
		default:
			fs.Usage()
			return config.Config{}, fmt.Errorf("unknown --optin value %q", value)
		}
	}

	cfg.Tailscale = tailscale || tailscaleWithProxy
	effectivePortSpec := portSpec
	if tailscaleWithProxy && effectivePortSpec == "" {
		// Static validation assumes both roles without inheriting PORT.
		appPort := "?"
		if !static {
			if inherited := os.Getenv("PORT"); inherited != "" {
				if _, err := parsePort(inherited); err != nil {
					fs.Usage()
					return config.Config{}, fmt.Errorf("invalid PORT: %w", err)
				}
				appPort = inherited
			}
		}
		effectivePortSpec = appPort + ":?"
	}

	if !static {
		cfg.Root, err = filepath.Abs(".")
		if err != nil {
			return config.Config{}, err
		}
	}

	if effectivePortSpec != "" {
		if static {
			_, _, cfg.ProxyEnabled, err = parsePortRoles(effectivePortSpec)
		} else {
			cfg.AppPort, cfg.ProxyPort, cfg.ProxyEnabled, err = parsePortSpec(cfg.Root, effectivePortSpec)
		}
		if err != nil {
			fs.Usage()
			return config.Config{}, err
		}
		cfg.HasAppPort = true
	}

	var sleepSet, drainTimeoutSet bool
	fs.Visit(func(f *flag.Flag) {
		sleepSet = sleepSet || f.Name == "sleep"
		drainTimeoutSet = drainTimeoutSet || f.Name == "green-blue.timeout"
	})
	if sleepSet {
		if cfg.SleepAfter <= 0 {
			fs.Usage()
			return config.Config{}, errors.New("--sleep requires a positive duration (for example 15m)")
		}
		if !cfg.ProxyEnabled {
			fs.Usage()
			return config.Config{}, errors.New("--sleep requires a proxy port (-p app:proxy or -TT)")
		}
	}

	if cfg.SelfDev && (!cfg.CommentsEnabled || !cfg.ProxyEnabled) {
		fs.Usage()
		return config.Config{}, errors.New("--optin dev requires --optin comments and a proxy port (-p app:proxy)")
	}

	if cfg.Tailscale && !cfg.HasAppPort {
		fs.Usage()
		return config.Config{}, errors.New("-T requires -p app port")
	}

	if cfg.HealthPath != "" {
		if !cfg.HasAppPort {
			fs.Usage()
			return config.Config{}, errors.New("-h requires -p app port")
		}
		if !strings.HasPrefix(cfg.HealthPath, "/") {
			fs.Usage()
			return config.Config{}, errors.New("-h requires an absolute path starting with /")
		}
	}

	if drainTimeoutSet && !cfg.GreenBlue {
		fs.Usage()
		return config.Config{}, errors.New("--green-blue.timeout requires --green-blue")
	}
	if cfg.GreenBlue {
		if !cfg.ProxyEnabled || cfg.HealthPath == "" {
			fs.Usage()
			return config.Config{}, errors.New("--green-blue requires a proxy port (-p app:proxy or -TT) and a health endpoint (-h)")
		}
		if cfg.DrainTimeout <= 0 {
			fs.Usage()
			return config.Config{}, errors.New("--green-blue.timeout requires a positive duration (for example 15s or 15m)")
		}
	}

	cleanedBefore, err := cleanCommands(befores, "--e.before")
	if err != nil {
		fs.Usage()
		return config.Config{}, err
	}
	cfg.Before = cleanedBefore

	cleanedAfter, err := cleanCommands(afters, "--e.after")
	if err != nil {
		fs.Usage()
		return config.Config{}, err
	}
	cfg.After = cleanedAfter

	cleanedExcludes, err := cleanExcludes(excludes)
	if err != nil {
		fs.Usage()
		return config.Config{}, err
	}
	cfg.Excludes = cleanedExcludes

	cleanedExcludeGlobs, err := cleanExcludeGlobs(excludeGlobs)
	if err != nil {
		fs.Usage()
		return config.Config{}, err
	}
	cfg.ExcludeGlobs = cleanedExcludeGlobs

	if static {
		fs.Visit(func(f *flag.Flag) {
			if repeated, ok := f.Value.(*repeatableStrings); ok {
				values[f.Name] = *repeated
			} else {
				values[f.Name] = []string{f.Value.String()}
			}
		})
	}
	return cfg, nil
}

func envDisabled(name string) bool {
	enabled, err := strconv.ParseBool(strings.TrimSpace(os.Getenv(name)))
	return err == nil && !enabled
}

const usageText = `Usage: gust -e <cmd> [-e <cmd>]... [--e.before <cmd>]... [--e.after <cmd>]... [-p <port>|<app:proxy>] [-h <path>] [--sleep <duration>] [--green-blue] [--green-blue.timeout <duration>] [-T|-TT] [--no-watch] [--no-ctl] [--exclude <path>] [--exclude.glob <glob>] [--optin <feature>]... [-v]

Flags:
  -e <cmd>              required; separate /bin/sh -c commands run in order, fail-fast;
                       the last command is the supervised app
  --e.before <cmd>      command to run before each rerun, repeatable, fail-fast
  --e.after <cmd>       command to run after each start, repeatable
  -p <port>             set app port, or app:proxy ports; ? selects a free port
  -h <path>             check health endpoint at path; requires app port
  --sleep <duration>    stop the idle app and wake on request; requires a proxy
  --green-blue         experimental: switch to a ready replacement, then drain old requests;
                       requires a proxy and -h, and the app must honor PORT
  --green-blue.timeout <duration>
                       maximum drain time (default 30s); requires --green-blue
  -T                    expose proxy port, or app port without proxy, via Tailscale Serve
  -TT                   enable Tailscale Serve and proxy; app uses PORT or a free port,
                        proxy uses a free port; explicit -p wins
  --no-watch           disable file watching; rerun with r or gust ctl rerun
  --no-ctl             disable the local control socket; terminal keys still work
  --exclude <path>      exclude path prefix from file watching; repeatable
  --exclude.glob <glob> exclude matching paths from file watching; repeatable
  --optin <feature>     enable optional feature; repeatable: comments, sounds, dev
                        comments: browser comments UI/API and gust ctl comments
                        sounds: ambient rain/thunder controls in the Gust panel
                        dev: work on Gust itself; enables Ctrl+click selection of any
                             element, including Gust's own UI, and page reload after
                             proxy reconnect; requires comments and proxy
  --legacy-comment-anchors
                        disable value-based comment anchors and keep the older
                        positional selectors (env GUST_COMMENT_ANCHOR_V2=0)
  --legacy-comment-text
                        keep the earlier broad partial-text matching; the
                        default is tighter id/attribute/same-parent text hints
                        (env GUST_COMMENT_ANCHOR_HINTS=0)
  -v                    enable verbose Gust logs

Run "gust man" for a brief manual and samples.
`

func cleanCommands(values []string, flagName string) ([]string, error) {
	cleaned := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			return nil, fmt.Errorf("%s requires a non-empty command", flagName)
		}
		cleaned = append(cleaned, value)
	}
	return cleaned, nil
}

// parsePortRoles validates a non-empty spec without probing. A zero port
// denotes a dynamic port if its role is enabled.
func parsePortRoles(spec string) (appPort int, proxyPort int, proxyEnabled bool, err error) {
	if strings.Count(spec, ":") > 1 {
		return 0, 0, false, fmt.Errorf("invalid -p value %q", spec)
	}

	parts := strings.Split(spec, ":")
	if parts[0] == "" {
		return 0, 0, false, errors.New("invalid app port: proxy requires a known app port; use ? for a free port")
	}
	proxyEnabled = len(parts) == 2 && parts[1] != ""
	if parts[0] != "?" {
		appPort, err = parsePort(parts[0])
		if err != nil {
			return 0, 0, false, fmt.Errorf("invalid app port: %w", err)
		}
	}
	if proxyEnabled && parts[1] != "?" {
		proxyPort, err = parsePort(parts[1])
		if err != nil {
			return 0, 0, false, fmt.Errorf("invalid proxy port: %w", err)
		}
	}
	if proxyEnabled && appPort != 0 && appPort == proxyPort {
		return 0, 0, false, errors.New("proxy port must differ from app port")
	}
	return appPort, proxyPort, proxyEnabled, nil
}

func parsePortSpec(root, spec string) (appPort int, proxyPort int, proxyEnabled bool, err error) {
	appPort, proxyPort, proxyEnabled, err = parsePortRoles(spec)
	if err != nil {
		return 0, 0, false, err
	}
	// Fixed ports are already known, so a dynamic app can avoid a fixed proxy.
	if appPort == 0 {
		appPort, err = stablePort(root, "app", proxyPort)
		if err != nil {
			return 0, 0, false, fmt.Errorf("select app port: %w", err)
		}
	}
	if proxyEnabled && proxyPort == 0 {
		proxyPort, err = stablePort(root, "proxy", appPort)
		if err != nil {
			return 0, 0, false, fmt.Errorf("select proxy port: %w", err)
		}
	}
	return appPort, proxyPort, proxyEnabled, nil
}

const (
	firstLocalPort = 10000
	localPortCount = 20000 // below Tailscale's HTTPS port range and typical ephemeral ports
)

// stablePort lets nettw probe path-derived candidates. Port selection is not a
// reservation: the app needs the port in its environment before it can bind.
func stablePort(root, role string, exclude int) (int, error) {
	seed := root + "\x00" + role
	for i := range 10 {
		candidateSeed := seed
		if i > 0 {
			candidateSeed += "\x00" + strconv.Itoa(i)
		}
		port, err := nettw.ParsePortOrPickAnother("?",
			nettw.WithIgnoreInvalidPort(true),
			nettw.WithSeed(candidateSeed),
			nettw.WithPortRange(firstLocalPort, firstLocalPort+localPortCount-1),
			nettw.WithMaxTries(localPortCount),
		)
		if err != nil {
			return 0, err
		}
		if port.Int != exclude {
			return port.Int, nil
		}
	}
	return 0, errors.New("could not find a distinct free port")
}

func parsePort(value string) (int, error) {
	if value == "" {
		return 0, errors.New("empty port")
	}
	port, err := strconv.Atoi(value)
	if err != nil {
		return 0, err
	}
	if port < 1 || port > 65535 {
		return 0, fmt.Errorf("port %d out of range 1..65535", port)
	}
	return port, nil
}

func cleanExcludes(values []string) ([]string, error) {
	cleaned := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			return nil, errors.New("--exclude requires a non-empty path")
		}
		path := filepath.Clean(value)
		if filepath.IsAbs(path) {
			return nil, fmt.Errorf("--exclude must be relative: %s", value)
		}
		if path == "." {
			return nil, errors.New("--exclude cannot be project root")
		}
		cleaned = append(cleaned, path)
	}
	return cleaned, nil
}

func cleanExcludeGlobs(values []string) ([]string, error) {
	cleaned := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			return nil, errors.New("--exclude.glob requires a non-empty glob")
		}
		if filepath.IsAbs(value) {
			return nil, fmt.Errorf("--exclude.glob must be relative: %s", value)
		}
		if value == "." {
			return nil, errors.New("--exclude.glob cannot be project root")
		}
		if _, err := filepath.Match(value, ""); err != nil {
			return nil, fmt.Errorf("--exclude.glob has invalid syntax %q: %w", value, err)
		}
		cleaned = append(cleaned, filepath.Clean(value))
	}
	return cleaned, nil
}

type repeatableStrings []string

func (s *repeatableStrings) String() string {
	return strings.Join(*s, ",")
}

func (s *repeatableStrings) Set(value string) error {
	*s = append(*s, value)
	return nil
}
