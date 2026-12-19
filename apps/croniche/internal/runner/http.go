package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var varRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expandVars replaces ${NAME} with env[NAME]; unknown names stay as written.
func expandVars(s string, env map[string]string) string {
	return varRef.ReplaceAllStringFunc(s, func(m string) string {
		if v, ok := env[m[2:len(m)-1]]; ok {
			return v
		}
		return m
	})
}

// executeHTTP sends req.HTTP and passes a log of the exchange to emit: the
// request line (URL as written), the response status, then the body. It has
// the same contract as execute.
func executeHTTP(ctx context.Context, req Request, emit func([]byte) error, ended func()) (res Result, interrupted bool) {
	defer ended()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if req.TimeoutSec > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, time.Duration(req.TimeoutSec)*time.Second)
		defer stop()
	}
	// emit runs on this goroutine: once the job stops, bound its writes as execute does
	defer context.AfterFunc(ctx, ended)()

	atLineStart := true
	out := func(b []byte) bool {
		if len(b) > 0 {
			atLineStart = b[len(b)-1] == '\n'
		}
		if emit(b) != nil {
			cancel()
			return false
		}
		return true
	}
	line := func(s string) bool {
		if !atLineStart {
			s = "\n" + s
		}
		return out([]byte(s + "\n"))
	}
	fail := func(err error) (Result, bool) {
		switch ctx.Err() {
		case context.DeadlineExceeded:
			return Result{ExitCode: 1, TimedOut: true}, false
		case context.Canceled: // the client, shutdown or a failed emit
			return Result{}, true
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // ue quotes the expanded URL, which may carry secrets
		}
		line("error: " + err.Error())
		return Result{ExitCode: 1}, false
	}

	h := req.HTTP
	if !line("> " + h.Method + " " + h.URL) {
		return fail(nil)
	}
	var body io.Reader
	if h.Body != "" {
		body = strings.NewReader(expandVars(h.Body, req.Env))
	}
	hr, err := http.NewRequestWithContext(ctx, h.Method, expandVars(h.URL, req.Env), body)
	if err != nil {
		return fail(err)
	}
	for k, v := range h.Headers {
		hr.Header.Set(k, expandVars(v, req.Env))
	}
	resp, err := (&http.Client{}).Do(hr)
	if err != nil {
		return fail(err)
	}
	defer resp.Body.Close()
	if !line("< " + resp.Status) {
		return fail(nil)
	}
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 && !out(buf[:n]) {
			return fail(nil)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return fail(err)
		}
	}

	ok := resp.StatusCode == h.ExpectStatus || h.ExpectStatus == 0 && resp.StatusCode/100 == 2
	if !ok {
		want := "2xx"
		if h.ExpectStatus != 0 {
			want = fmt.Sprint(h.ExpectStatus)
		}
		line(fmt.Sprintf("expected %s, got %d", want, resp.StatusCode))
		return Result{ExitCode: 1}, false
	}
	return Result{}, false
}
