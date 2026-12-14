package spec

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dector/kdly/pkg/parser"
)

// Scalar and repeatable run fields with a direct CLI mapping.
var fields = []struct {
	node, flag string
	kind       parser.ValueType
}{
	{"health", "h", parser.ValueTypeString},
	{"sleep", "sleep", parser.ValueTypeString},
	{"no-watch", "no-watch", parser.ValueTypeBoolean},
	{"no-ctl", "no-ctl", parser.ValueTypeBoolean},
	{"opt-in", "optin", parser.ValueTypeString},
	{"legacy-comment-anchors", "legacy-comment-anchors", parser.ValueTypeBoolean},
	{"legacy-comment-text", "legacy-comment-text", parser.ValueTypeBoolean},
	{"verbose", "v", parser.ValueTypeBoolean},
}

func encode(values map[string][]string) string {
	var b strings.Builder
	line := func(depth int, text string) { fmt.Fprintln(&b, strings.Repeat("    ", depth)+text) }
	first := func(key string) string {
		if v := values[key]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	group := func(depth int, name, child, flag string) {
		if len(values[flag]) == 0 {
			return
		}
		line(depth, name+" {")
		for _, value := range values[flag] {
			line(depth+1, child+" "+quote(value))
		}
		line(depth, "}")
	}

	line(0, "gust version=1 {")
	line(1, "run {")
	line(2, "commands {")
	group(3, "before", "sh", "e.before")
	for _, value := range values["e"] {
		line(3, "exec "+quote(value))
	}
	group(3, "after", "sh", "e.after")
	line(2, "}")
	if spec := first("p"); spec != "" {
		app, proxy, hasProxy := strings.Cut(spec, ":")
		port := func(value string) string {
			if value == "?" {
				return `"auto"`
			}
			n, _ := strconv.Atoi(value) // already validated by the CLI parser
			return strconv.Itoa(n)
		}
		text := "ports app=" + port(app)
		if hasProxy {
			if proxy == "" {
				text += ` proxy="off"`
			} else {
				text += " proxy=" + port(proxy)
			}
		}
		line(2, text)
	}
	if value := first("green-blue"); value != "" {
		text := "green-blue"
		if value == "false" {
			text += " #false"
		}
		if timeout := first("green-blue.timeout"); timeout != "" {
			text += " drain-timeout=" + quote(timeout)
		}
		line(2, text)
	}
	// TT wins over T; explicit false has the same effect as omission for both.
	if first("TT") == "true" {
		line(2, `tailscale "auto-proxy"`)
	} else if first("T") == "true" {
		line(2, `tailscale "serve"`)
	}
	if len(values["exclude"])+len(values["exclude.glob"]) != 0 {
		line(2, "exclude {")
		for _, value := range values["exclude"] {
			line(3, "path "+quote(value))
		}
		for _, value := range values["exclude.glob"] {
			line(3, "glob "+quote(value))
		}
		line(2, "}")
	}
	for _, f := range fields {
		for _, value := range values[f.flag] {
			if f.kind == parser.ValueTypeBoolean {
				line(2, f.node+" #"+value)
			} else {
				line(2, f.node+" "+quote(value))
			}
		}
	}
	line(1, "}")
	line(0, "}")
	return b.String()
}

// quote emits a KDL2 string, including escapes for disallowed literal code points.
func quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\', '"':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if unicode.IsPrint(r) {
				b.WriteRune(r)
			} else {
				fmt.Fprintf(&b, `\u{%x}`, r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func exportArgs(input string) ([]string, error) {
	if !utf8.ValidString(input) {
		return nil, errors.New("spec must be valid UTF-8")
	}
	doc, err := parser.New().WithAllowDuplicateProperties(true).WithDisableTypeAnnotations(true).Parse(input)
	if err != nil {
		return nil, err
	}
	if len(doc.Nodes) != 1 || doc.Nodes[0].Name != "gust" {
		return nil, errors.New("expected one gust version=1 node")
	}
	root := doc.Nodes[0]
	if len(root.Arguments) != 0 || len(root.Properties) != 1 || root.Properties[0].Key != "version" ||
		root.Properties[0].Value.Type != parser.ValueTypeNumber || root.Properties[0].Value.Value != "1" {
		return nil, errors.New("expected gust version=1")
	}
	if len(root.Children) != 1 || root.Children[0].Name != "run" {
		return nil, errors.New("expected one run node; only launch specs are supported")
	}
	var argv []string
	if err := decodeRun(root.Children[0], &argv); err != nil {
		return nil, err
	}
	if _, err := launchFlags(argv); err != nil {
		return nil, err
	}
	return argv, nil
}

func decodeRun(run parser.Node, argv *[]string) error {
	if err := block(run); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, n := range run.Children {
		if n.Name != "opt-in" && seen[n.Name] {
			return fmt.Errorf("duplicate run field %q", n.Name)
		}
		seen[n.Name] = true
		var err error
		switch n.Name {
		case "commands":
			err = decodeCommands(n, argv)
		case "exclude":
			err = decodeGroup(n, argv, map[string]string{"path": "exclude", "glob": "exclude.glob"})
		case "ports":
			err = decodePorts(n, argv)
		case "green-blue":
			err = decodeGreenBlue(n, argv)
		case "tailscale":
			err = decodeTailscale(n, argv)
		default:
			err = fmt.Errorf("unknown run field %q", n.Name)
			for _, f := range fields {
				if n.Name == f.node {
					err = decodeValue(n, argv, f.flag, f.kind)
					break
				}
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func decodeCommands(n parser.Node, argv *[]string) error {
	if err := block(n); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, child := range n.Children {
		switch child.Name {
		case "before", "after":
			if seen[child.Name] {
				return fmt.Errorf("duplicate commands group %q", child.Name)
			}
			seen[child.Name] = true
			if err := decodeGroup(child, argv, map[string]string{"sh": "e." + child.Name}); err != nil {
				return err
			}
		case "exec":
			if err := decodeExec(child, argv); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unknown commands field %q", child.Name)
		}
	}
	return nil
}

func decodeExec(n parser.Node, argv *[]string) error {
	if len(n.Arguments) != 0 {
		return decodeValue(n, argv, "e", parser.ValueTypeString)
	}
	if len(n.Properties) != 0 {
		if len(n.Properties) != 1 || n.Properties[0].Key != "parallel" || n.Properties[0].Value.Type != parser.ValueTypeBoolean {
			return errors.New("exec only accepts a boolean parallel property")
		}
		if n.Properties[0].Value.Value == "true" {
			return errors.New("parallel exec is not supported")
		}
	}
	return decodeGroup(parser.Node{Name: n.Name, Children: n.Children}, argv, map[string]string{"sh": "e"})
}

func decodeGroup(n parser.Node, argv *[]string, names map[string]string) error {
	if err := block(n); err != nil {
		return err
	}
	for _, child := range n.Children {
		name, ok := names[child.Name]
		if !ok {
			return fmt.Errorf("unknown %s field %q", n.Name, child.Name)
		}
		if err := decodeValue(child, argv, name, parser.ValueTypeString); err != nil {
			return err
		}
	}
	return nil
}

func decodePorts(n parser.Node, argv *[]string) error {
	if len(n.Arguments) != 0 || len(n.Children) != 0 {
		return errors.New("ports expects app and optional proxy properties")
	}
	var app, proxy string
	var hasProxy bool
	for _, p := range n.Properties {
		value := p.Value.Value
		switch {
		case p.Value.Type == parser.ValueTypeNumber:
			// Validate the numeric range and port combination in the CLI parser.
			if _, err := strconv.Atoi(value); err != nil {
				return fmt.Errorf("ports %s must be an integer", p.Key)
			}
		case p.Value.Type == parser.ValueTypeString && value == "auto":
			value = "?"
		case p.Value.Type == parser.ValueTypeString && value == "off" && p.Key == "proxy":
			value = ""
		default:
			return fmt.Errorf("invalid ports %s value", p.Key)
		}
		switch p.Key {
		case "app":
			if app != "" {
				return errors.New("duplicate ports app property")
			}
			app = value
		case "proxy":
			if hasProxy {
				return errors.New("duplicate ports proxy property")
			}
			proxy, hasProxy = value, true
		default:
			return fmt.Errorf("unknown ports property %q", p.Key)
		}
	}
	if app == "" {
		return errors.New("ports requires app")
	}
	if hasProxy {
		app += ":" + proxy
	}
	*argv = append(*argv, "-p", app)
	return nil
}

func decodeGreenBlue(n parser.Node, argv *[]string) error {
	if len(n.Children) != 0 || len(n.Arguments) > 1 || (len(n.Arguments) == 1 && n.Arguments[0].Type != parser.ValueTypeBoolean) {
		return errors.New("green-blue expects an optional boolean argument and drain-timeout property")
	}
	value := "true"
	if len(n.Arguments) == 1 {
		value = n.Arguments[0].Value
	}
	*argv = append(*argv, boolFlag("green-blue", value))
	if len(n.Properties) > 0 {
		if len(n.Properties) != 1 || n.Properties[0].Key != "drain-timeout" || n.Properties[0].Value.Type != parser.ValueTypeString {
			return errors.New("green-blue only accepts a string drain-timeout property")
		}
		*argv = append(*argv, "--green-blue.timeout", n.Properties[0].Value.Value)
	}
	return nil
}

func decodeTailscale(n parser.Node, argv *[]string) error {
	value, err := argument(n, parser.ValueTypeString)
	if err != nil {
		return err
	}
	switch value {
	case "serve":
		*argv = append(*argv, "-T")
	case "auto-proxy":
		*argv = append(*argv, "-TT")
	default:
		return errors.New(`tailscale expects "serve" or "auto-proxy"`)
	}
	return nil
}

func block(n parser.Node) error {
	if len(n.Arguments) != 0 || len(n.Properties) != 0 || len(n.Children) == 0 {
		return fmt.Errorf("%s expects a non-empty child block", n.Name)
	}
	return nil
}

func argument(n parser.Node, kind parser.ValueType) (string, error) {
	if len(n.Arguments) != 1 || n.Arguments[0].Type != kind || len(n.Properties) != 0 || len(n.Children) != 0 {
		return "", fmt.Errorf("%s expects one %s argument", n.Name, kind)
	}
	return n.Arguments[0].Value, nil
}

func decodeValue(n parser.Node, argv *[]string, name string, kind parser.ValueType) error {
	value, err := argument(n, kind)
	if err != nil {
		return err
	}
	if kind == parser.ValueTypeBoolean {
		*argv = append(*argv, boolFlag(name, value))
	} else {
		*argv = append(*argv, flagName(name), value)
	}
	return nil
}

func boolFlag(name, value string) string {
	if value == "true" {
		return flagName(name)
	}
	return flagName(name) + "=false"
}

func flagName(name string) string {
	if len(name) == 1 {
		return "-" + name
	}
	return "--" + name
}
