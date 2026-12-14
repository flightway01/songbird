package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// FieldError is one problem with the file, tied to a field path such as
// "backends[1].base_url". Line is set for decoding problems.
type FieldError struct {
	Path    string
	Line    int
	Message string
}

func (e FieldError) Error() string {
	switch {
	case e.Path != "" && e.Line > 0:
		return fmt.Sprintf("%s (line %d): %s", e.Path, e.Line, e.Message)
	case e.Path != "":
		return fmt.Sprintf("%s: %s", e.Path, e.Message)
	case e.Line > 0:
		return fmt.Sprintf("line %d: %s", e.Line, e.Message)
	}
	return e.Message
}

// Errors is every problem found in one file.
type Errors []FieldError

func (es Errors) Error() string {
	lines := make([]string, len(es))
	for i, e := range es {
		lines[i] = e.Error()
	}
	return strings.Join(lines, "\n")
}

// ResolvePath picks the config file path: the flag if set, else
// SONGBIRD_CONFIG, else DefaultPath.
func ResolvePath(flagValue string, getenv func(string) string) string {
	if flagValue != "" {
		return flagValue
	}
	if v := getenv(EnvConfig); v != "" {
		return v
	}
	return DefaultPath
}

// Load reads, decodes, overrides from the environment and validates one file.
// getenv is os.Getenv in production. On any problem the error is Errors (or
// a plain error when the file cannot be read).
func Load(path string, getenv func(string) string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, err
	}
	cfg.resolvePaths(filepath.Dir(path))
	cfg.applyEnv(getenv)
	if errs := cfg.Validate(); len(errs) > 0 {
		return nil, errs
	}
	return cfg, nil
}

// Parse decodes YAML strictly over the defaults. It does not validate.
func Parse(data []byte) (*Config, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, Errors{{Message: err.Error()}}
	}
	if len(root.Content) == 0 {
		return nil, Errors{{Message: "config file is empty"}}
	}
	if errs := removedSettings(&root); len(errs) > 0 {
		return nil, errs
	}
	cfg := Default()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	err := dec.Decode(cfg)
	if err == nil {
		// A second document in the same file is not allowed.
		var extra yaml.Node
		if dec.Decode(&extra) != io.EOF {
			return nil, Errors{{Message: "config file must hold exactly one YAML document"}}
		}
		cfg.normalize()
		return cfg, nil
	}
	var te *yaml.TypeError
	if !errors.As(err, &te) {
		return nil, Errors{{Message: err.Error()}}
	}
	paths := linePaths(&root)
	out := make(Errors, 0, len(te.Errors))
	for _, msg := range te.Errors {
		out = append(out, typeErrorToField(msg, paths))
	}
	return nil, out
}

// typeErrorToField turns "line N: message" into a FieldError with the path
// of the first field that starts on line N.
func typeErrorToField(msg string, paths map[int]string) FieldError {
	rest, ok := strings.CutPrefix(msg, "line ")
	if !ok {
		return FieldError{Message: msg}
	}
	num, text, ok := strings.Cut(rest, ": ")
	if !ok {
		return FieldError{Message: msg}
	}
	line, err := strconv.Atoi(num)
	if err != nil {
		return FieldError{Message: msg}
	}
	// Strip Go type names from the library's wording; they mean nothing to
	// an operator.
	if i := strings.Index(text, " not found in type "); i >= 0 {
		text = "unknown " + text[:i]
	}
	return FieldError{Path: paths[line], Line: line, Message: text}
}

// linePaths maps each line to the path of the first field (in document
// order) that starts on it.
func linePaths(root *yaml.Node) map[int]string {
	out := map[int]string{}
	var walk func(n *yaml.Node, path string)
	walk = func(n *yaml.Node, path string) {
		switch n.Kind {
		case yaml.DocumentNode:
			for _, c := range n.Content {
				walk(c, path)
			}
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				k, v := n.Content[i], n.Content[i+1]
				p := k.Value
				if path != "" {
					p = path + "." + k.Value
				}
				if _, seen := out[k.Line]; !seen {
					out[k.Line] = p
				}
				walk(v, p)
			}
		case yaml.SequenceNode:
			for i, c := range n.Content {
				p := fmt.Sprintf("%s[%d]", path, i)
				if _, seen := out[c.Line]; !seen {
					out[c.Line] = p
				}
				walk(c, p)
			}
		}
	}
	walk(root, "")
	return out
}

// resolvePaths makes relative paths relative to dir.
func (c *Config) resolvePaths(dir string) {
	abs := func(p *string) {
		if *p != "" && !filepath.IsAbs(*p) {
			*p = filepath.Join(dir, *p)
		}
	}
	abs(&c.DataDir)
	if c.Log.RouteRecord != "stdout" {
		abs(&c.Log.RouteRecord)
	}
	abs(&c.Log.Audit)
	abs(&c.Server.TLS.CertFile)
	abs(&c.Server.TLS.KeyFile)
	abs(&c.Routing.TableFile)
	for i := range c.Backends {
		abs(&c.Backends[i].CredentialFile)
	}
}

// applyEnv applies the documented overrides.
func (c *Config) applyEnv(getenv func(string) string) {
	if v := getenv(EnvListen); v != "" {
		c.Server.Listen = v
	}
	if v := getenv(EnvDataDir); v != "" {
		c.DataDir = v
	}
}
