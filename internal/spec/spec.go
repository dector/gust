// Package spec converts Gust launch arguments to and from KDL2.
package spec

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/dector/gust/internal/cli"
)

const usage = `Usage:
  gust spec import -- <gust-args...>  print a KDL2 launch spec
  gust spec export <file.kdl|->       validate and print a shell command (- reads stdin)
  gust spec --help

Only Gust launch arguments are supported. Neither command runs Gust or the app.
`

// Run handles the spec subcommand without starting or contacting a Gust instance.
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		if _, err := io.WriteString(stdout, usage); err != nil {
			fmt.Fprintf(stderr, "gust spec: %v\n", err)
			return 1
		}
		return 0
	}

	var output string
	var err error
	switch {
	case len(args) >= 3 && args[0] == "import" && args[1] == "--":
		output, err = importArgs(args[2:])
	case len(args) == 2 && args[0] == "export":
		var input []byte
		if args[1] == "-" {
			input, err = io.ReadAll(stdin)
		} else {
			input, err = os.ReadFile(args[1])
		}
		if err != nil {
			fmt.Fprintf(stderr, "gust spec: %v\n", err)
			return 1
		}
		var argv []string
		argv, err = exportArgs(string(input))
		if err == nil {
			output = shellCommand(argv)
		}
	default:
		fmt.Fprint(stderr, usage)
		return 2
	}
	if err != nil {
		fmt.Fprintf(stderr, "gust spec: %v\n", err)
		return 2
	}
	if _, err := io.WriteString(stdout, output); err != nil {
		fmt.Fprintf(stderr, "gust spec: %v\n", err)
		return 1
	}
	return 0
}

func importArgs(args []string) (string, error) {
	values, err := launchFlags(args)
	if err != nil {
		return "", err
	}
	return encode(values), nil
}

func launchFlags(args []string) (map[string][]string, error) {
	for _, arg := range args {
		if !utf8.ValidString(arg) || strings.ContainsRune(arg, 0) {
			return nil, errors.New("arguments must be valid UTF-8 and cannot contain NUL")
		}
	}
	if len(args) > 0 {
		switch args[0] {
		case "ctl", "man", "skill", "spec":
			return nil, errors.New("only Gust launch arguments are supported")
		}
	}
	values, err := cli.LaunchFlags(args)
	if errors.Is(err, flag.ErrHelp) {
		return nil, errors.New("help is not a launch invocation")
	}
	return values, err
}

func shellCommand(args []string) string {
	parts := []string{"gust"}
	for _, arg := range args {
		if arg == "" || strings.ContainsFunc(arg, func(r rune) bool {
			return !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_@%+=:,./-", r)
		}) {
			arg = "'" + strings.ReplaceAll(arg, "'", "'\"'\"'") + "'"
		}
		parts = append(parts, arg)
	}
	return strings.Join(parts, " ") + "\n"
}
