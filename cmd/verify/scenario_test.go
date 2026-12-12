package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// stand-in service: POST /things answers a new id, GET /things/t-1 answers it back.
func standIn(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /things", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Content-Type") != "application/json" || !json.Valid(body) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("X-Seen-Traceparent", r.Header.Get("traceparent"))
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"t-1","name":"kettle","tags":[]}`))
	})
	mux.HandleFunc("GET /things/t-1", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"t-1","name":"kettle"}`))
	})
	mux.HandleFunc("GET /things", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"items":[{"id":"t-0","name":"pot"},{"id":"t-1","name":"kettle"}]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestRunStepCapturesAndReuses(t *testing.T) {
	srv := standIn(t)
	vars := map[string]string{}
	create := Step{Name: "create", Method: "POST", Path: "/things", Body: json.RawMessage(`{"name":"kettle"}`),
		Status: 201, Expect: map[string]any{"name": "kettle", "tags": []any{}}, Capture: map[string]string{"id": "id"}}
	if res := runStep(context.Background(), srv.Client(), srv.URL, create, vars); res.Problem != "" {
		t.Fatalf("create: %s", res.Problem)
	}
	if vars["id"] != "t-1" {
		t.Fatalf("captured id = %q, want t-1", vars["id"])
	}
	read := Step{Name: "read", Method: "GET", Path: "/things/{id}", Status: 200}
	res := runStep(context.Background(), srv.Client(), srv.URL, read, vars)
	if res.Problem != "" || res.Path != "/things/t-1" {
		t.Fatalf("read: problem %q, path %q", res.Problem, res.Path)
	}
	if len(res.TraceID) != 32 {
		t.Fatalf("trace id %q is not 32 hex characters", res.TraceID)
	}
}

func TestRunStepReportsWhatDiffers(t *testing.T) {
	srv := standIn(t)
	for _, tc := range []struct {
		name string
		step Step
		want string
	}{
		{"status", Step{Name: "s", Method: "GET", Path: "/things/t-1", Status: 404}, "status 200, want 404"},
		{"field", Step{Name: "s", Method: "GET", Path: "/things/t-1", Status: 200, Expect: map[string]any{"name": "pot"}}, `field "name" is "kettle", want "pot"`},
		{"missing", Step{Name: "s", Method: "GET", Path: "/things/t-1", Status: 200, Expect: map[string]any{"items": []any{}}}, `field "items" is missing, want []`},
		{"capture", Step{Name: "s", Method: "GET", Path: "/things/t-1", Status: 200, Capture: map[string]string{"n": "count"}}, `cannot capture "n"`},
		{"unfilled", Step{Name: "s", Method: "GET", Path: "/things/{id}", Status: 200}, "no earlier step captured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runStep(context.Background(), srv.Client(), srv.URL, tc.step, map[string]string{})
			if !strings.Contains(res.Problem, tc.want) {
				t.Fatalf("problem = %q, want it to contain %q", res.Problem, tc.want)
			}
		})
	}
}

func TestRunStepIncludes(t *testing.T) {
	srv := standIn(t)
	for _, tc := range []struct {
		name    string
		field   string
		want    map[string]any
		problem string
	}{
		{"one element matches", "items", map[string]any{"name": "kettle"}, ""},
		{"no element matches", "items", map[string]any{"name": "pan"}, `no element of "items" has {"name":"pan"}`},
		{"fields from two elements", "items", map[string]any{"id": "t-0", "name": "kettle"}, `no element of "items"`},
		{"not a list", "name", map[string]any{"name": "kettle"}, `no element of "name"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step := Step{Name: "s", Method: "GET", Path: "/things", Status: 200, Includes: map[string]map[string]any{tc.field: tc.want}}
			res := runStep(context.Background(), srv.Client(), srv.URL, step, map[string]string{})
			if tc.problem == "" && res.Problem != "" || !strings.Contains(res.Problem, tc.problem) {
				t.Fatalf("problem = %q, want %q", res.Problem, tc.problem)
			}
		})
	}
}

func TestParseScenarioRefuses(t *testing.T) {
	for name, data := range map[string]string{
		"no steps":      `{"name":"x","steps":[]}`,
		"unknown field": `{"name":"x","steps":[{"name":"a","method":"GET","path":"/a","status":200,"expects":{}}]}`,
		"no status":     `{"name":"x","steps":[{"name":"a","method":"GET","path":"/a"}]}`,
		"relative path": `{"name":"x","steps":[{"name":"a","method":"GET","path":"a","status":200}]}`,
	} {
		if _, err := parseScenario([]byte(data)); err == nil {
			t.Errorf("%s: parseScenario accepted it", name)
		}
	}
}

func TestLinesForPicksOneRequest(t *testing.T) {
	output := strings.Join([]string{
		`{"time":"t","level":"INFO","msg":"request","method":"PUT","path":"/items/42","status":200,"duration":1,"remote_addr":"x","trace_id":"aaaa","span_id":"1"}`,
		`{"time":"t","level":"ERROR","msg":"panic recovered","panic":"boom","trace_id":"bbbb","span_id":"2"}`,
		`{"time":"t","level":"INFO","msg":"request","method":"PUT","path":"/items/42","status":409,"duration":1,"remote_addr":"x","trace_id":"bbbb","span_id":"2"}`,
		`{"time":"t","level":"INFO","msg":"server starting","addr":":1"}`,
	}, "\n")
	got := linesFor(output, "bbbb", 160)
	want := []string{"ERROR panic recovered panic=boom", "INFO  request method=PUT path=/items/42 status=409"}
	if len(got) != len(want) {
		t.Fatalf("got %d lines %q, want %d", len(got), got, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("line %d = %q, want %q", i, got[i], want[i])
		}
	}
	if lines := linesFor(output, "", 160); len(lines) != 0 {
		t.Errorf("an empty trace id matched %d lines", len(lines))
	}
}

func TestWriteStepPrintsTheAnswerWhenVerbose(t *testing.T) {
	st := Step{Name: "listed", Method: "GET", Path: "/items", Status: 200}
	passed := Result{Step: st, Status: 200, Body: `{"items":[{"name":"kettle"}]}`}
	for _, tc := range []struct {
		name    string
		res     Result
		verbose bool
		want    []string
		not     []string
	}{
		{"a passing step, not verbose, is one line", passed, false,
			[]string{"  ok   listed           GET    /items -> 200\n"}, []string{"answer:"}},
		{"a passing step, verbose, shows the body", passed, true,
			[]string{"  ok   listed", `       answer: {"items":[{"name":"kettle"}]}`}, nil},
		{"a passing step with no body, verbose, says so", Result{Step: st, Status: 204}, true,
			[]string{"       answer: (no body)"}, nil},
		{"a failed step shows what differed and the body either way",
			Result{Step: st, Status: 500, Body: "boom", Problem: "status 500, want 200"}, false,
			[]string{"  FAIL listed", "       status 500, want 200", "       answer: boom"}, nil},
		{"a failed step with no body does not claim one",
			Result{Step: st, Status: 500, Problem: "status 500, want 200"}, true,
			[]string{"  FAIL listed"}, []string{"answer:"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			writeStep(&out, st, tc.res, tc.verbose)
			for _, w := range tc.want {
				if !strings.Contains(out.String(), w) {
					t.Errorf("output lacks %q:\n%s", w, out.String())
				}
			}
			for _, n := range tc.not {
				if strings.Contains(out.String(), n) {
					t.Errorf("output has %q and should not:\n%s", n, out.String())
				}
			}
		})
	}
}
