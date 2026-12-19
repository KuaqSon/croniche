package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"time"
)

// stopTimeout bounds the wait for the runner to end a cancelled job: by then
// it has sent SIGKILL, so only output left in the pipe can be cut short.
const stopTimeout = graceTime + time.Second

type Client struct{ Socket string }

// Run sends req, copies the job's output to out and returns its result.
// Cancelling ctx stops the job and returns ctx.Err() once the runner reports
// its process group gone, or after stopTimeout; a result that arrives first
// still wins. A connection that ends without a result returns ErrLost.
func (c Client) Run(ctx context.Context, req Request, out io.Writer) (Result, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.Socket)
	if err != nil {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		return Result{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer conn.Close()
	// Half-closing tells the runner to stop the job; it closes the connection
	// once the job's process group is gone.
	defer context.AfterFunc(ctx, func() {
		conn.SetReadDeadline(time.Now().Add(stopTimeout))
		if uc, ok := conn.(*net.UnixConn); !ok || uc.CloseWrite() != nil {
			conn.Close()
		}
	})()

	lost := func(err error) (Result, error) {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		return Result{}, fmt.Errorf("%w: %v", ErrLost, err)
	}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return lost(err)
	}
	dec := json.NewDecoder(conn)
	for {
		var m message
		if err := dec.Decode(&m); err != nil {
			return lost(err)
		}
		if m.Result != nil {
			return *m.Result, nil
		}
		if _, err := out.Write(m.Output); err != nil {
			return Result{}, err // returning closes the connection, which stops the job
		}
	}
}
