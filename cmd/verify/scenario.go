package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strings"
)

// A Scenario is the hand-run written down once: real requests, in order,
// each with the answer it must get.
type Scenario struct {
	Name  string `json:"name"`
	Steps []Step `json:"steps"`
}

// A Step is one request and the answer it must get.
type Step struct {
	Name   string `json:"name"`
	Method string `json:"method"`
	// Path may use {name} for a value an earlier step captured.
	Path string `json:"path"`
	// Body, when present, is sent as JSON.
	Body json.RawMessage `json:"body,omitempty"`
	// Status is the status code the answer must carry.
	Status int `json:"status"`
	// Expect lists top-level fields of the JSON answer and the value each must have.
	Expect map[string]any `json:"expect,omitempty"`
	// Includes names top-level lists of the answer and, for each, the fields
	// that at least one of its elements must have.
	Includes map[string]map[string]any `json:"includes,omitempty"`
	// Capture keeps top-level string fields of the answer for later steps: name -> field.
	Capture map[string]string `json:"capture,omitempty"`
}

// Result is what one step got.
type Result struct {
	Step    Step
	Path    string // the path after captured values were filled in
	TraceID string // the trace id this request carried in its traceparent header
	Status  int
	Body    string
	Problem string // empty when the step passed
}

// parseScenario reads a scenario file and refuses one that could not be run.
func parseScenario(data []byte) (Scenario, error) {
	var sc Scenario
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&sc); err != nil {
		return sc, fmt.Errorf("not a scenario: %w", err)
	}
	if len(sc.Steps) == 0 {
		return sc, fmt.Errorf("scenario %q has no steps", sc.Name)
	}
	for i, st := range sc.Steps {
		if st.Name == "" || st.Method == "" || !strings.HasPrefix(st.Path, "/") || st.Status == 0 {
			return sc, fmt.Errorf("step %d needs a name, a method, a path that starts with / and a status", i+1)
		}
	}
	return sc, nil
}

// fill replaces each {name} in path with the value captured under that name.
func fill(path string, vars map[string]string) (string, error) {
	for name, value := range vars {
		path = strings.ReplaceAll(path, "{"+name+"}", value)
	}
	if i := strings.Index(path, "{"); i >= 0 {
		return "", fmt.Errorf("path %s uses a value no earlier step captured", path)
	}
	return path, nil
}

// newTraceparent returns a W3C traceparent header value and the trace id inside it.
func newTraceparent() (header, traceID string) {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	traceID = hex.EncodeToString(b[:16])
	return "00-" + traceID + "-" + hex.EncodeToString(b[16:]) + "-01", traceID
}

// runStep sends one request to base and judges the answer. Captured values
// are read from vars and written back to it.
func runStep(ctx context.Context, client *http.Client, base string, st Step, vars map[string]string) Result {
	res := Result{Step: st, Path: st.Path}
	path, err := fill(st.Path, vars)
	if err != nil {
		res.Problem = err.Error()
		return res
	}
	res.Path = path

	var body io.Reader
	if len(st.Body) > 0 {
		body = bytes.NewReader(st.Body)
	}
	req, err := http.NewRequestWithContext(ctx, st.Method, base+path, body)
	if err != nil {
		res.Problem = err.Error()
		return res
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	header, traceID := newTraceparent()
	req.Header.Set("traceparent", header)
	res.TraceID = traceID

	resp, err := client.Do(req)
	if err != nil {
		res.Problem = "no answer: " + err.Error()
		return res
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	res.Status = resp.StatusCode
	res.Body = strings.TrimSpace(string(raw))

	if resp.StatusCode != st.Status {
		res.Problem = fmt.Sprintf("status %d, want %d", resp.StatusCode, st.Status)
		return res
	}
	if len(st.Expect) == 0 && len(st.Includes) == 0 && len(st.Capture) == 0 {
		return res
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		res.Problem = "the answer is not a JSON object"
		return res
	}
	for _, field := range sortedKeys(st.Expect) {
		want := st.Expect[field]
		if have, ok := got[field]; !ok {
			res.Problem = fmt.Sprintf("field %q is missing, want %s", field, show(want))
			return res
		} else if !reflect.DeepEqual(have, want) {
			res.Problem = fmt.Sprintf("field %q is %s, want %s", field, show(have), show(want))
			return res
		}
	}
	for _, field := range sortedKeys(st.Includes) {
		if want := st.Includes[field]; !hasElement(got[field], want) {
			res.Problem = fmt.Sprintf("no element of %q has %s; got %s", field, show(want), show(got[field]))
			return res
		}
	}
	for _, name := range sortedKeys(st.Capture) {
		field := st.Capture[name]
		value, ok := got[field].(string)
		if !ok || value == "" {
			res.Problem = fmt.Sprintf("cannot capture %q: field %q is not a string in the answer", name, field)
			return res
		}
		vars[name] = value
	}
	return res
}

// hasElement reports whether list is a JSON array holding an object that has
// every field of want with that value.
func hasElement(list any, want map[string]any) bool {
	elements, _ := list.([]any)
	return slices.ContainsFunc(elements, func(e any) bool {
		obj, _ := e.(map[string]any)
		for field, value := range want {
			if have, ok := obj[field]; !ok || !reflect.DeepEqual(have, value) {
				return false
			}
		}
		return obj != nil
	})
}

// linesFor picks, from the service's output, the log lines that carry traceID.
func linesFor(output, traceID string, limit int) []string {
	var out []string
	for line := range strings.SplitSeq(output, "\n") {
		if traceID != "" && strings.Contains(line, `"trace_id":"`+traceID+`"`) {
			out = append(out, formatLogLine(line, limit))
		}
	}
	return out
}

// formatLogLine turns one JSON log line into "LEVEL msg key=value ...", leaving
// out the fields that only repeat what the step already shows. A value longer
// than limit is cut; a limit of 0 cuts nothing.
func formatLogLine(line string, limit int) string {
	dec := json.NewDecoder(strings.NewReader(line))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return line
	}
	level, msg := "", ""
	var rest []string
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return line
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return line
		}
		key, _ := keyTok.(string)
		value := string(raw)
		var s string
		if json.Unmarshal(raw, &s) == nil {
			value = s
		}
		switch key {
		case "level":
			level = value
		case "msg":
			msg = value
		case "time", "trace_id", "span_id", "remote_addr", "duration":
		default:
			value = strings.Join(strings.Fields(value), " ")
			if limit > 0 && len(value) > limit {
				value = value[:limit] + "…"
			}
			rest = append(rest, key+"="+value)
		}
	}
	return strings.TrimSpace(fmt.Sprintf("%-5s %s %s", level, msg, strings.Join(rest, " ")))
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func show(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}
