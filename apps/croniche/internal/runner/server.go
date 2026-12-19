package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	requestTimeout = 10 * time.Second
	shutdownGrace  = time.Second
	maxRequest     = 16 << 20 // the app allows 2 MiB per job, and JSON escaping grows it at most 6 times
)

// writeTimeout bounds flushing output and the result once a job has ended.
var writeTimeout = 30 * time.Second

// Serve runs one job per connection until ctx is cancelled or Accept fails for
// good: like net/http.Server, it retries temporary errors (out of descriptors,
// an aborted connection) with a growing pause. It stops every running job
// before it returns, and closes l.
func Serve(ctx context.Context, l net.Listener) error {
	jobs, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(ctx, func() { l.Close() })()
	var wg sync.WaitGroup
	var pause time.Duration
	for {
		c, err := l.Accept()
		if err != nil && ctx.Err() == nil && temporary(err) {
			pause = min(max(2*pause, 5*time.Millisecond), time.Second)
			slog.Warn("runner accept failed; retrying", "err", err, "in", pause)
			select {
			case <-time.After(pause):
			case <-ctx.Done():
			}
			continue
		}
		pause = 0
		if err != nil {
			cancel()
			wg.Wait()
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		wg.Add(1)
		go func() { defer wg.Done(); handle(jobs, c) }()
	}
}

func temporary(err error) bool {
	var t interface{ Timeout() bool }
	return errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) ||
		errors.Is(err, syscall.ECONNABORTED) || errors.As(err, &t) && t.Timeout()
}

func handle(srv context.Context, c net.Conn) {
	defer c.Close()
	// Shutdown expires pending reads. Output keeps flowing while the job winds down;
	// once the job is gone, writes get only shutdownGrace.
	var over atomic.Bool
	defer context.AfterFunc(srv, func() {
		c.SetReadDeadline(time.Now())
		if over.Load() {
			c.SetWriteDeadline(time.Now().Add(shutdownGrace))
		}
	})()
	enc := json.NewEncoder(c)
	// bound lets queued output and the result flush, once the job is gone
	bound := func() {
		over.Store(true)
		c.SetWriteDeadline(time.Now().Add(writeTimeout))
		if srv.Err() != nil {
			c.SetWriteDeadline(time.Now().Add(shutdownGrace))
		}
	}

	var req Request
	c.SetReadDeadline(time.Now().Add(requestTimeout))
	if srv.Err() != nil {
		return // the deadline above may have overwritten the shutdown one
	}
	if err := json.NewDecoder(io.LimitReader(c, maxRequest)).Decode(&req); err != nil {
		if srv.Err() == nil {
			bound()
			enc.Encode(message{Result: &Result{ExitCode: -1, Error: "bad request: " + err.Error()}})
		}
		return
	}
	if srv.Err() != nil {
		return
	}
	c.SetReadDeadline(time.Time{})

	ctx, cancel := context.WithCancel(srv)
	defer cancel()
	go func() { io.Copy(io.Discard, c); cancel() }() // the client closing the connection stops the job

	// no write deadline while the job runs: a slow client must not cost a healthy job
	run := execute
	if req.HTTP != nil {
		run = executeHTTP
	}
	res, interrupted := run(ctx, req, func(b []byte) error { return enc.Encode(message{Output: b}) }, bound)
	if interrupted {
		return // no result: the client sees the connection end
	}
	bound()
	enc.Encode(message{Result: &res})
}
