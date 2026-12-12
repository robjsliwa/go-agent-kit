// Command verify builds the real server, starts it on a free port, sends it
// each domain's scenario (internal/<domain>/scenario.json) and stops it.
//
//	go tool verify                                # every scenario
//	go tool verify internal/items/scenario.json   # one scenario
//	go tool verify -v                             # also print the service's log lines for every step
//
// A failed step prints what was expected, what came back, and the lines the
// service logged for that one request, found by the trace id the step sent.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

func main() {
	verbose := flag.Bool("v", false, "for every step, not only a failed one, print the answer's body and the service's log lines")
	flag.Parse()
	if err := run(context.Background(), os.Stdout, flag.Args(), *verbose); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "verify:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, out io.Writer, files []string, verbose bool) error {
	if len(files) == 0 {
		found, err := filepath.Glob("internal/*/scenario.json")
		if err != nil {
			return err
		}
		files = found
	}
	if len(files) == 0 {
		return errors.New("no scenario found: expected internal/<domain>/scenario.json (run from the repository's top directory)")
	}
	scenarios := make([]Scenario, 0, len(files))
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		sc, err := parseScenario(data)
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		scenarios = append(scenarios, sc)
	}

	srv, err := start(ctx)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(out, "verify: server up")

	client := newClient(5 * time.Second)
	steps, failed := 0, 0
	for i, sc := range scenarios {
		_, _ = fmt.Fprintf(out, "%s (%s)\n", sc.Name, files[i])
		vars := map[string]string{}
		for n, st := range sc.Steps {
			res := runStep(ctx, client, srv.base, st, vars)
			steps++
			writeStep(out, st, res, verbose)
			if res.Problem != "" {
				failed++
			}
			if res.Problem != "" || verbose {
				printLines(out, srv, res.TraceID, verbose)
			}
			if res.Problem != "" {
				if left := len(sc.Steps) - n - 1; left > 0 {
					_, _ = fmt.Fprintf(out, "       %d later steps not run: they depend on this one\n", left)
				}
				break
			}
		}
	}

	exit := srv.stop()
	_, _ = fmt.Fprintf(out, "verify: %d run, %d failed; server stopped (exit %d)\n", steps, failed, exit)
	if failed > 0 {
		return errors.New("a step failed against the real server. `go tool verify -v` prints the service's lines uncut. Fix the service; if the behaviour changed on purpose, change the step in scenario.json and say so in your report")
	}
	if exit != 0 {
		return fmt.Errorf("every step passed, but the server did not stop cleanly on SIGTERM (exit %d). Its last lines:\n%s", exit, tail(srv.output.String(), 5))
	}
	return nil
}

// writeStep prints one step's line: ok or FAIL, its name, the request and the
// status. A failed step is followed by what differed and the answer's body. With
// verbose, a passing step's body is printed too, so that a saved run shows what
// the service answered and not only that the step's expectations held.
func writeStep(out io.Writer, st Step, res Result, verbose bool) {
	mark := "ok  "
	if res.Problem != "" {
		mark = "FAIL"
	}
	_, _ = fmt.Fprintf(out, "  %s %-16s %-6s %s -> %d\n", mark, st.Name, st.Method, st.Path, res.Status)
	if res.Problem != "" {
		_, _ = fmt.Fprintf(out, "       %s\n", res.Problem)
	}
	switch {
	case res.Body != "":
		if res.Problem != "" || verbose {
			_, _ = fmt.Fprintf(out, "       answer: %s\n", res.Body)
		}
	case verbose && res.Problem == "":
		_, _ = fmt.Fprintln(out, "       answer: (no body)")
	}
}

// printLines prints the lines the service logged for one request. The
// request line is written after the answer is sent, so wait briefly for it.
func printLines(out io.Writer, srv *server, traceID string, verbose bool) {
	limit := 160
	if verbose {
		limit = 0
	}
	var lines []string
	for range 25 {
		if lines = linesFor(srv.output.String(), traceID, limit); len(lines) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(lines) == 0 {
		_, _ = fmt.Fprintln(out, "       the service logged no line carrying this request's trace id")
		return
	}
	_, _ = fmt.Fprintln(out, "       the service's lines for this request:")
	for _, line := range lines {
		_, _ = fmt.Fprintf(out, "         %s\n", line)
	}
}

type server struct {
	base   string
	output *syncBuffer
	cancel context.CancelFunc
	done   chan error
	dir    string
}

// start builds ./cmd/server into a temporary binary, starts it on a free
// port and waits until /health answers. It starts the binary, never `go run`:
// `go run` is a parent process that does not pass a signal on to the server.
func start(ctx context.Context) (*server, error) {
	dir, err := os.MkdirTemp("", "verify-")
	if err != nil {
		return nil, err
	}
	bin := filepath.Join(dir, "server")
	build := exec.CommandContext(ctx, "go", "build", "-o", bin, "./cmd/server")
	if msg, err := build.CombinedOutput(); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("the server does not build:\n%s", msg)
	}

	port, err := freePort(ctx)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}

	runCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(runCtx, bin)
	cmd.Env = append(os.Environ(), "PORT="+port, "OTLP_ENDPOINT=")
	output := &syncBuffer{}
	cmd.Stdout = output
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 15 * time.Second
	if err := cmd.Start(); err != nil {
		cancel()
		_ = os.RemoveAll(dir)
		return nil, err
	}
	srv := &server{base: "http://127.0.0.1:" + port, output: output, cancel: cancel, done: make(chan error, 1), dir: dir}
	go func() { srv.done <- cmd.Wait() }()

	client := newClient(500 * time.Millisecond)
	deadline := time.After(10 * time.Second)
	for {
		select {
		case err := <-srv.done:
			_ = os.RemoveAll(dir)
			return nil, fmt.Errorf("the server exited before it answered /health (%w). Its last lines:\n%s", err, tail(output.String(), 5))
		case <-deadline:
			srv.stop()
			return nil, fmt.Errorf("the server did not answer /health within 10s. Its last lines:\n%s", tail(output.String(), 5))
		default:
		}
		if healthy(ctx, client, srv.base) {
			return srv, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// newClient returns a client that opens one connection per request and closes
// it. A kept-alive connection that was opened and never used makes the
// server's graceful shutdown wait five seconds for it, which looked like a
// server that would not stop.
func newClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: &http.Transport{DisableKeepAlives: true}}
}

func healthy(ctx context.Context, client *http.Client, base string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/health", nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// stop sends SIGTERM, waits for the server to finish and returns its exit code.
func (s *server) stop() int {
	s.cancel()
	err := <-s.done
	_ = os.RemoveAll(s.dir)
	var exitErr *exec.ExitError
	switch {
	case errors.As(err, &exitErr):
		return exitErr.ExitCode()
	case err == nil, errors.Is(err, context.Canceled):
		return 0
	default:
		return -1
	}
}

func freePort(ctx context.Context) (string, error) {
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer func() { _ = l.Close() }()
	_, port, err := net.SplitHostPort(l.Addr().String())
	return port, err
}

// tail returns the last n log lines of the service's output, formatted.
func tail(output string, n int) string {
	var lines []string
	for line := range strings.SplitSeq(strings.TrimSpace(output), "\n") {
		if strings.HasPrefix(line, `{"time"`) {
			lines = append(lines, "  "+formatLogLine(line, 160))
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	if len(lines) == 0 {
		return "  (it logged nothing)"
	}
	return strings.Join(lines, "\n")
}

// syncBuffer is a bytes.Buffer the server's output goroutine and the runner can share.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
