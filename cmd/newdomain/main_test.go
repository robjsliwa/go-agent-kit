package main

import (
	"bytes"
	"encoding/json"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScaffoldCreatesFormattedHexagonalSlice(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/svc\n\ngo 1.26.1\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}

	var out bytes.Buffer
	if err := scaffold(root, "deliveries", "", "queued,in_transit,delivered", &out); err == nil {
		t.Fatalf("scaffold deliveries with underscore state: want error, got nil")
	}

	out.Reset()
	if err := scaffold(root, "deliveries", "", "queued,dispatched,delivered", &out); err != nil {
		t.Fatalf("scaffold deliveries: %v", err)
	}
	if !strings.Contains(out.String(), "created internal/deliveries (8 files, states: queued,dispatched,delivered)") {
		t.Fatalf("unexpected output: %q", out.String())
	}

	fset := token.NewFileSet()
	for _, spec := range domainFiles {
		path := filepath.Join(root, spec.relPath("deliveries"))
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("missing generated file %s: %v", path, err)
		}
		if _, err := parser.ParseFile(fset, path, src, parser.AllErrors); err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
	}

	scenario, err := os.ReadFile(filepath.Join(root, "internal", "deliveries", "scenario.json"))
	if err != nil {
		t.Fatalf("read scenario.json: %v", err)
	}
	if !json.Valid(scenario) || !strings.Contains(string(scenario), `"path": "/deliveries/{id}"`) || !strings.Contains(string(scenario), `"status": "queued"`) || !strings.Contains(string(scenario), `"includes": {"items": {"status": "queued"}}`) {
		t.Fatalf("expected a JSON scenario for /deliveries that starts in state queued and requires the list to include it:\n%s", scenario)
	}

	domainSrc, err := os.ReadFile(filepath.Join(root, "internal", "deliveries", "domain.go"))
	if err != nil {
		t.Fatalf("read domain.go: %v", err)
	}
	if !strings.Contains(string(domainSrc), "type Delivery struct") || !strings.Contains(string(domainSrc), "type Dispatched struct{}") {
		t.Fatalf("expected singular Delivery and Dispatched state in domain.go:\n%s", domainSrc)
	}

	handlerSrc, err := os.ReadFile(filepath.Join(root, "internal", "deliveries", "http", "handler.go"))
	if err != nil {
		t.Fatalf("read handler.go: %v", err)
	}
	if !strings.Contains(string(handlerSrc), `enum:"queued,dispatched,delivered"`) {
		t.Fatalf("expected Huma enum tag in handler.go:\n%s", handlerSrc)
	}
	if !strings.Contains(string(handlerSrc), "Items []DeliveryBody `json:\"items\"") {
		t.Fatalf("expected the list body to be an object with an items array (api-rules.yaml):\n%s", handlerSrc)
	}
}

func TestScaffoldRejectsInvalidOrExistingDomains(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/svc\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, "internal", "orders"), 0o755); err != nil {
		t.Fatalf("mkdir orders: %v", err)
	}

	cases := []struct {
		domain string
		states string
		want   string
	}{
		{"platform", "pending,active", "reserved"},
		{"Order", "pending,active", "lowercase plural"},
		{"order", "pending,active", "ending in 's'"},
		{"orders", "pending,active", "already exists"},
		{"invoices", "draft", "at least 2"},
		{"invoices", "draft,draft", "duplicate state"},
	}

	for _, tc := range cases {
		var out bytes.Buffer
		err := scaffold(root, tc.domain, "", tc.states, &out)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("scaffold(%q, %q) err = %v, want substring %q", tc.domain, tc.states, err, tc.want)
		}
	}
}
