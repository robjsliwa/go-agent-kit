package main

import (
	"bytes"
	"embed"
	"errors"
	"flag"
	"fmt"
	"go/format"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"text/template"
	"unicode"
)

//go:embed templates/*.tmpl
var templateFS embed.FS

var (
	validPlural = regexp.MustCompile(`^[a-z][a-z0-9]*s$`)
	validIdent  = regexp.MustCompile(`^[a-z][a-z0-9]*$`)
)

type stateSpec struct {
	Name   string
	Pascal string
}

type templateData struct {
	Module         string
	Domain         string
	Singular       string
	PascalDomain   string
	PascalSingular string
	States         []stateSpec
	InitialState   stateSpec
	EnumCSV        string
}

type fileSpec struct {
	tmplName string
	relPath  func(domain string) string
}

var domainFiles = []fileSpec{
	{"domain.go", func(d string) string { return filepath.Join("internal", d, "domain.go") }},
	{"service.go", func(d string) string { return filepath.Join("internal", d, "service.go") }},
	{"service_test.go", func(d string) string { return filepath.Join("internal", d, "service_test.go") }},
	{"memory.go", func(d string) string { return filepath.Join("internal", d, "store", "memory.go") }},
	{"memory_test.go", func(d string) string { return filepath.Join("internal", d, "store", "memory_test.go") }},
	{"handler.go", func(d string) string { return filepath.Join("internal", d, "http", "handler.go") }},
	{"handler_test.go", func(d string) string { return filepath.Join("internal", d, "http", "handler_test.go") }},
}

func main() {
	root := flag.String("root", ".", "repository root containing go.mod")
	singularFlag := flag.String("singular", "", "override singular noun (default derived from plural domain)")
	statesFlag := flag.String("states", "pending,active", "comma-separated lifecycle states (at least 2)")
	flag.Parse()

	if flag.NArg() != 1 {
		_, _ = fmt.Fprintln(os.Stderr, "usage: go run ./tools/newdomain [-root dir] [-singular noun] [-states s1,s2,...] <plural-domain>")
		os.Exit(1)
	}

	if err := scaffold(*root, flag.Arg(0), *singularFlag, *statesFlag, os.Stdout); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "newdomain: %v\n", err)
		os.Exit(1)
	}
}

func scaffold(root, domain, singularOverride, statesCSV string, out io.Writer) error {
	if domain == "platform" || domain == "internal" {
		return fmt.Errorf("%q is reserved for shared infrastructure; choose a plural business domain name such as 'orders'", domain)
	}
	if !validPlural.MatchString(domain) || len(domain) < 3 {
		return fmt.Errorf("domain %q must be a lowercase plural identifier ending in 's' (for example 'orders' or 'shipments')", domain)
	}
	if token.Lookup(domain).IsKeyword() {
		return fmt.Errorf("domain %q is a Go keyword", domain)
	}

	singular := singularOverride
	if singular == "" {
		singular = singularize(domain)
	}
	if singular == "" || singular == domain || token.Lookup(singular).IsKeyword() {
		return fmt.Errorf("could not derive a distinct singular identifier from %q; pass -singular <noun>", domain)
	}

	states, enumCSV, err := parseStates(statesCSV)
	if err != nil {
		return err
	}

	targetDir := filepath.Join(root, "internal", domain)
	if _, err := os.Stat(targetDir); err == nil {
		return fmt.Errorf("internal/%s already exists; edit that domain directly instead of re-scaffolding", domain)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat %s: %w", targetDir, err)
	}

	modPath, err := readModulePath(filepath.Join(root, "go.mod"))
	if err != nil {
		return err
	}

	tmpls, err := template.ParseFS(templateFS, "templates/*.tmpl")
	if err != nil {
		return fmt.Errorf("parse embedded templates: %w", err)
	}

	data := templateData{
		Module:         modPath,
		Domain:         domain,
		Singular:       singular,
		PascalDomain:   upperFirst(domain),
		PascalSingular: upperFirst(singular),
		States:         states,
		InitialState:   states[0],
		EnumCSV:        enumCSV,
	}

	rendered := make(map[string][]byte, len(domainFiles))
	for _, spec := range domainFiles {
		var buf bytes.Buffer
		if err := tmpls.ExecuteTemplate(&buf, spec.tmplName, data); err != nil {
			return fmt.Errorf("render %s: %w", spec.tmplName, err)
		}
		formatted, err := format.Source(buf.Bytes())
		if err != nil {
			return fmt.Errorf("format %s: %w", spec.tmplName, err)
		}
		rendered[spec.relPath(domain)] = formatted
	}

	for _, spec := range domainFiles {
		rel := spec.relPath(domain)
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", filepath.Dir(full), err)
		}
		if err := os.WriteFile(full, rendered[rel], 0o644); err != nil {
			return fmt.Errorf("write %s: %w", full, err)
		}
	}

	// The scenario is JSON, not Go, so it is rendered without gofmt.
	var scenario bytes.Buffer
	if err := tmpls.ExecuteTemplate(&scenario, "scenario.json", data); err != nil {
		return fmt.Errorf("render scenario.json: %w", err)
	}
	if err := os.WriteFile(filepath.Join(targetDir, "scenario.json"), scenario.Bytes(), 0o644); err != nil {
		return fmt.Errorf("write scenario.json: %w", err)
	}

	_, _ = fmt.Fprintf(out, "created internal/%s (%d files, states: %s); next run: make generate && make check\n", domain, len(domainFiles)+1, enumCSV)
	return nil
}

func parseStates(csv string) ([]stateSpec, string, error) {
	parts := strings.Split(csv, ",")
	seen := make(map[string]bool, len(parts))
	var states []stateSpec
	var names []string
	for _, raw := range parts {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if !validIdent.MatchString(s) || token.Lookup(s).IsKeyword() {
			return nil, "", fmt.Errorf("invalid state %q: states must be lowercase identifiers (for example -states pending,paid,shipped,cancelled)", s)
		}
		if seen[s] {
			return nil, "", fmt.Errorf("duplicate state %q in -states", s)
		}
		seen[s] = true
		states = append(states, stateSpec{Name: s, Pascal: upperFirst(s)})
		names = append(names, s)
	}
	if len(states) < 2 {
		return nil, "", errors.New("-states requires at least 2 distinct states so State forms a closed sum type")
	}
	return states, strings.Join(names, ","), nil
}

func singularize(plural string) string {
	switch {
	case strings.HasSuffix(plural, "ies") && len(plural) > 3:
		return strings.TrimSuffix(plural, "ies") + "y"
	case strings.HasSuffix(plural, "ses") || strings.HasSuffix(plural, "xes") ||
		strings.HasSuffix(plural, "zes") || strings.HasSuffix(plural, "ches") ||
		strings.HasSuffix(plural, "shes"):
		return strings.TrimSuffix(plural, "es")
	default:
		return strings.TrimSuffix(plural, "s")
	}
}

func upperFirst(s string) string {
	if s == "" {
		return ""
	}
	r := []rune(s)
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}

func readModulePath(goModPath string) (string, error) {
	data, err := os.ReadFile(goModPath)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", goModPath, err)
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "module "); ok {
			mod := strings.TrimSpace(rest)
			if mod != "" {
				return mod, nil
			}
		}
	}
	return "", fmt.Errorf("no module directive found in %s", goModPath)
}
