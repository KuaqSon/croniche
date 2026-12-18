package mcpserver

import (
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// Per token: 2 requests a second with bursts of 30, and one manual run a
// minute with bursts of 3.
const (
	requestRate  = 2
	requestBurst = 30
	runEvery     = time.Minute
	runBurst     = 3
)

type tokenLimits struct{ requests, runs *rate.Limiter }

// ponytail: entries are never removed; there are only a handful of tokens.
type limits struct {
	mu sync.Mutex
	m  map[int64]*tokenLimits
}

func newLimits() *limits { return &limits{m: map[int64]*tokenLimits{}} }

func (l *limits) get(id int64) *tokenLimits {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.m[id]
	if t == nil {
		t = &tokenLimits{rate.NewLimiter(requestRate, requestBurst), rate.NewLimiter(rate.Every(runEvery), runBurst)}
		l.m[id] = t
	}
	return t
}

// take uses one event of lim now, or says how long until one is free.
func take(lim *rate.Limiter, now time.Time) (wait time.Duration, ok bool) {
	r := lim.ReserveN(now, 1)
	if d := r.DelayFrom(now); d > 0 {
		r.CancelAt(now)
		return d, false
	}
	return 0, true
}

func seconds(d time.Duration) int64 { return int64((d + time.Second - 1) / time.Second) }

// limitRequests answers 429 once a token goes over its request rate.
func (d *deps) limitRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _, _ := caller(r.Context())
		if wait, ok := take(d.lim.get(id).requests, d.now()); !ok {
			w.Header().Set("Retry-After", strconv.FormatInt(seconds(wait), 10))
			http.Error(w, http.StatusText(http.StatusTooManyRequests), http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// takeRun uses one of a token's manual runs.
func (d *deps) takeRun(id int64) error {
	if wait, ok := take(d.lim.get(id).runs, d.now()); !ok {
		return toolErr(fmt.Sprintf("rate limit exceeded, retry in %ds", seconds(wait)))
	}
	return nil
}
