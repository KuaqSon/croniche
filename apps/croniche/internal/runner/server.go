package runner

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"sync"
	"time"
)

const (
	requestTimeout = 10 * time.Second
	writeTimeout   = 30 * time.Second // a client that stops reading this long loses its job
	maxRequest     = 1 << 20
)

// Serve runs one job per connection until ctx is cancelled or Accept fails.
// It stops every running job before it returns, and closes l.
func Serve(ctx context.Context, l net.Listener) error {
	jobs, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(ctx, func() { l.Close() })()
	var wg sync.WaitGroup
	for {
		c, err := l.Accept()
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

func handle(ctx context.Context, c net.Conn) {
	defer c.Close()
	enc := json.NewEncoder(c)
	send := func(m message) error {
		c.SetWriteDeadline(time.Now().Add(writeTimeout))
		return enc.Encode(m)
	}

	var req Request
	c.SetReadDeadline(time.Now().Add(requestTimeout))
	if err := json.NewDecoder(io.LimitReader(c, maxRequest)).Decode(&req); err != nil {
		send(message{Result: &Result{ExitCode: -1, Error: "bad request: " + err.Error()}})
		return
	}
	c.SetReadDeadline(time.Time{})

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { io.Copy(io.Discard, c); cancel() }() // the client closing the connection stops the job

	res := execute(ctx, req, func(b []byte) error { return send(message{Output: b}) })
	send(message{Result: &res})
}
