// Package runner executes jobs for the app over a Unix socket. Each connection
// carries one job: the client sends a Request, the runner streams {"output":...}
// messages and ends with {"result":...}. Closing the connection stops the job.
package runner

import "errors"

type Request struct {
	Command    string            `json:"command"`
	Workdir    string            `json:"workdir"`
	Env        map[string]string `json:"env"`
	TimeoutSec int               `json:"timeout_sec"`
	HTTP       *HTTPSpec         `json:"http,omitempty"` // when set, Command is ignored
}

// HTTPSpec is a request sent instead of a shell command. ${NAME} in URL,
// header values and Body is replaced from Request.Env.
type HTTPSpec struct {
	Method       string            `json:"method"`
	URL          string            `json:"url"`
	Headers      map[string]string `json:"headers,omitempty"`
	Body         string            `json:"body,omitempty"`
	ExpectStatus int               `json:"expect_status,omitempty"` // 0: any 2xx
}

type Result struct {
	ExitCode int    `json:"exit_code"` // 128+signal when killed; -1 when the job could not start
	TimedOut bool   `json:"timed_out"`
	Error    string `json:"error"` // set when the process could not start
}

// message is one line of the runner's reply; Output is base64 on the wire.
type message struct {
	Output []byte  `json:"output,omitempty"`
	Result *Result `json:"result,omitempty"`
}

var (
	ErrUnavailable = errors.New("runner unavailable")
	ErrLost        = errors.New("runner connection lost")
)
