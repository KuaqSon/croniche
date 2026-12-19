package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestExpandVars(t *testing.T) {
	env := map[string]string{"A": "x"}
	for in, want := range map[string]string{"${A}-$A-${B}": "x-$A-${B}", "${A}${A}": "xx", "": ""} {
		if got := expandVars(in, env); got != want {
			t.Errorf("expandVars(%q) = %q, want %q", in, got, want)
		}
	}
}

func statusServer(t *testing.T, code int) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }))
	t.Cleanup(srv.Close)
	return srv
}

// blockingServer answers only once the client has gone.
func blockingServer(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(srv.Close)
	return srv
}

func TestHTTPJobSuccess(t *testing.T) {
	var method, path, auth, body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		method, path, auth, body = r.Method, r.URL.Path, r.Header.Get("Authorization"), string(b)
		io.WriteString(w, "hello")
	}))
	defer srv.Close()
	out, res := run(t, startServer(t), Request{
		HTTP: &HTTPSpec{Method: "POST", URL: "${BASE}/p", Headers: map[string]string{"Authorization": "Bearer ${TOK}"}, Body: `{"k":"${TOK}"}`},
		Env:  map[string]string{"BASE": srv.URL, "TOK": "s3cr3t"},
	})
	if method != "POST" || path != "/p" || auth != "Bearer s3cr3t" || body != `{"k":"s3cr3t"}` {
		t.Fatalf("server got %s %s auth=%q body=%q", method, path, auth, body)
	}
	if res.ExitCode != 0 || !strings.Contains(out, "> POST ${BASE}/p\n") || !strings.Contains(out, "< 200 OK\n") || !strings.Contains(out, "hello") {
		t.Fatalf("out=%q res=%+v", out, res)
	}
}

func TestHTTPJobStatusMismatch(t *testing.T) {
	c := startServer(t)
	for _, tc := range []struct{ code, expect, exit int }{{500, 0, 1}, {204, 204, 0}, {200, 201, 1}} {
		out, res := run(t, c, Request{HTTP: &HTTPSpec{Method: "GET", URL: statusServer(t, tc.code).URL, ExpectStatus: tc.expect}})
		want := "expected 2xx, got 500"
		if tc.expect != 0 {
			want = fmt.Sprintf("expected %d, got %d", tc.expect, tc.code)
		}
		if res.ExitCode != tc.exit || tc.exit == 1 && !strings.Contains(out, want) {
			t.Fatalf("%+v: out=%q res=%+v", tc, out, res)
		}
	}
}

func TestHTTPJobNetworkError(t *testing.T) {
	c := startServer(t)
	for _, url := range []string{"http://127.0.0.1:1", "http://[::1"} {
		out, res := run(t, c, Request{HTTP: &HTTPSpec{Method: "GET", URL: url}})
		if res.ExitCode != 1 || !strings.Contains(out, "error: ") {
			t.Fatalf("%s: out=%q res=%+v", url, out, res)
		}
	}
}

func TestHTTPJobErrorHidesExpandedURL(t *testing.T) {
	c := startServer(t)
	for _, url := range []string{"http://127.0.0.1:1/?t=${TOK}", "http://[::1${TOK}/"} {
		out, res := run(t, c, Request{HTTP: &HTTPSpec{Method: "GET", URL: url}, Env: map[string]string{"TOK": "s3cr3t"}})
		if res.ExitCode != 1 || !strings.Contains(out, "error: ") || strings.Contains(out, "s3cr3t") {
			t.Fatalf("%s: out=%q res=%+v", url, out, res)
		}
	}
}

// endless streams zeros until the client goes away.
func endless(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.Copy(w, zeros{}) }))
	t.Cleanup(srv.Close)
	return srv
}

func stalledHTTP(t *testing.T, sock string, req Request) net.Conn {
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	json.NewEncoder(conn).Encode(req)
	return conn
}

func TestHTTPJobShutdownWithStalledClient(t *testing.T) {
	c, cancel, done := startCancellable(t)
	stalledHTTP(t, c.Socket, Request{HTTP: &HTTPSpec{Method: "GET", URL: endless(t).URL}, TimeoutSec: 60})
	time.Sleep(300 * time.Millisecond) // let the output back up
	cancel()
	waitServed(t, done, 4*time.Second)
}

func TestHTTPJobTimeoutWithStalledClient(t *testing.T) {
	old := writeTimeout
	writeTimeout = 500 * time.Millisecond
	t.Cleanup(func() { writeTimeout = old }) // after the server stops: cleanups run last-in first-out
	conn := stalledHTTP(t, startServer(t).Socket, Request{HTTP: &HTTPSpec{Method: "GET", URL: endless(t).URL}, TimeoutSec: 1})
	time.Sleep(3 * time.Second) // timeout plus two write deadlines: the runner must have given up by now
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	dec := json.NewDecoder(conn)
	for {
		var m message
		err := dec.Decode(&m)
		if m.Result != nil {
			t.Fatalf("stalled job kept its connection past the timeout: %+v", m.Result)
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				var se *json.SyntaxError
				if !errors.As(err, &se) {
					t.Fatalf("err=%v", err)
				}
			}
			return
		}
	}
}

func TestHTTPJobTimeout(t *testing.T) {
	start := time.Now()
	_, res := run(t, startServer(t), Request{HTTP: &HTTPSpec{Method: "GET", URL: blockingServer(t).URL}, TimeoutSec: 1})
	if d := time.Since(start); !res.TimedOut || res.ExitCode != 1 || d > 3*time.Second {
		t.Fatalf("res=%+v after %v", res, d)
	}
}

func TestHTTPJobStop(t *testing.T) {
	c := startServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := c.Run(ctx, Request{HTTP: &HTTPSpec{Method: "GET", URL: blockingServer(t).URL}, TimeoutSec: 60}, &bytes.Buffer{})
		errc <- err
	}()
	time.Sleep(200 * time.Millisecond)
	start := time.Now()
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) || time.Since(start) > time.Second {
		t.Fatalf("err=%v after %v", err, time.Since(start))
	}
}

func TestHTTPJobLargeBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.CopyN(w, zeros{}, 5<<20)
	}))
	defer srv.Close()
	var n countWriter
	res, err := startServer(t).Run(context.Background(), Request{HTTP: &HTTPSpec{Method: "GET", URL: srv.URL}, TimeoutSec: 60}, &n)
	head := len("> GET " + srv.URL + "\n< 200 OK\n")
	if err != nil || res.ExitCode != 0 || int(n) != head+5<<20 {
		t.Fatalf("n=%d res=%+v err=%v", n, res, err)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestHTTPJobIgnoresCommand(t *testing.T) {
	_, res := run(t, startServer(t), Request{Command: "exit 7", HTTP: &HTTPSpec{Method: "GET", URL: statusServer(t, 200).URL}})
	if res.ExitCode != 0 {
		t.Fatalf("res=%+v", res)
	}
}
