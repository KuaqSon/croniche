package schedule

import (
	"sync"
	"testing"
	"time"

	cron "github.com/netresearch/go-cron"
)

type fire struct {
	id int64
	at time.Time
}

type recorder struct {
	mu  sync.Mutex
	got []fire
	ch  chan fire
}

func newRecorder() *recorder { return &recorder{ch: make(chan fire, 1000)} }

func (r *recorder) fire(id int64, at time.Time) {
	r.mu.Lock()
	r.got = append(r.got, fire{id, at})
	r.mu.Unlock()
	r.ch <- fire{id, at}
}

func (r *recorder) fires() []fire {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]fire(nil), r.got...)
}

// step moves the fake clock and waits until the scheduler has re-armed its timer.
func step(fc *cron.FakeClock, d time.Duration) {
	fc.Advance(d)
	fc.BlockUntil(1)
}

func start(t *testing.T, at time.Time) (*Scheduler, *cron.FakeClock, *recorder) {
	t.Helper()
	fc := cron.NewFakeClock(at)
	r := newRecorder()
	return New(r.fire, cron.WithClock(fc)), fc, r
}

func wantFires(t *testing.T, got []fire, want ...fire) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("fires = %v, want %v", got, want)
	}
	for i := range want {
		if got[i].id != want[i].id || !got[i].at.Equal(want[i].at) {
			t.Fatalf("fires = %v, want %v", got, want)
		}
	}
}

func TestFiresAtScheduledTime(t *testing.T) {
	s, fc, r := start(t, utc("2027-03-01T10:00:30Z"))
	if err := s.Set(7, "*/5 * * * *", "UTC"); err != nil {
		t.Fatal(err)
	}
	s.Start()
	fc.BlockUntil(1)
	step(fc, 4*time.Minute+45*time.Second) // 10:05:15
	s.Stop()
	wantFires(t, r.fires(), fire{7, utc("2027-03-01T10:05:00Z")})
}

func TestJumpDeliversOnlyFirstMissedInstant(t *testing.T) {
	s, fc, r := start(t, utc("2027-03-01T10:30:00Z"))
	s.Set(1, "0 * * * *", "UTC")
	s.Start()
	fc.BlockUntil(1)
	step(fc, 3*time.Hour+10*time.Minute) // 13:40, past 11:00, 12:00, 13:00
	s.Stop()
	wantFires(t, r.fires(), fire{1, utc("2027-03-01T11:00:00Z")})
}

func TestSetReplaces(t *testing.T) {
	s, fc, r := start(t, utc("2027-03-01T10:00:00Z"))
	s.Set(1, "0 11 * * *", "UTC")
	s.Start()
	fc.BlockUntil(1)
	if err := s.Set(1, "0 12 * * *", "UTC"); err != nil {
		t.Fatal(err)
	}
	fc.BlockUntil(1)
	step(fc, 3*time.Hour)
	s.Stop()
	wantFires(t, r.fires(), fire{1, utc("2027-03-01T12:00:00Z")})
}

func TestSetInvalidKeepsPrevious(t *testing.T) {
	s, fc, r := start(t, utc("2027-03-01T10:00:00Z"))
	s.Set(1, "0 11 * * *", "UTC")
	for _, spec := range []string{"@every 1h", "CRON_TZ=UTC 0 0 * * *", "nope", ""} {
		if s.Set(1, spec, "UTC") == nil {
			t.Errorf("Set(%q) accepted", spec)
		}
	}
	if s.Set(1, "0 11 * * *", "Bad/Zone") == nil {
		t.Error("bad zone accepted")
	}
	s.Start()
	fc.BlockUntil(1)
	step(fc, 2*time.Hour)
	s.Stop()
	wantFires(t, r.fires(), fire{1, utc("2027-03-01T11:00:00Z")})
}

func TestRemove(t *testing.T) {
	s, fc, r := start(t, utc("2027-03-01T10:00:00Z"))
	s.Remove(99) // unknown, before start
	s.Set(1, "0 11 * * *", "UTC")
	s.Set(2, "0 11 * * *", "UTC")
	s.Start()
	fc.BlockUntil(1)
	s.Remove(1)
	s.Remove(1)
	s.Remove(99) // unknown, running
	fc.BlockUntil(1)
	step(fc, 2*time.Hour)
	s.Stop()
	wantFires(t, r.fires(), fire{2, utc("2027-03-01T11:00:00Z")})
}

func TestRemoveBeforeStart(t *testing.T) {
	s, fc, r := start(t, utc("2027-03-01T10:00:00Z"))
	s.Set(1, "0 11 * * *", "UTC")
	s.Remove(1)
	s.Start()
	fc.BlockUntil(1)
	step(fc, 2*time.Hour)
	s.Stop()
	wantFires(t, r.fires())
}

func TestFallBack(t *testing.T) {
	s, fc, r := start(t, utc("2027-11-07T04:10:00Z"))
	s.Set(1, "30 1 * * *", "America/New_York")
	s.Set(2, "0 * * * *", "America/New_York")
	s.Start()
	fc.BlockUntil(1)
	for i := 0; i < 40; i++ {
		step(fc, 5*time.Minute)
	}
	s.Stop()
	var once, hourly []time.Time
	for _, f := range r.fires() {
		if f.id == 1 {
			once = append(once, f.at)
		} else {
			hourly = append(hourly, f.at)
		}
	}
	if len(once) != 1 || !once[0].Equal(utc("2027-11-07T05:30:00Z")) {
		t.Errorf("30 1 * * * fired %v", once)
	}
	want := []time.Time{utc("2027-11-07T05:00:00Z"), utc("2027-11-07T06:00:00Z"), utc("2027-11-07T07:00:00Z")}
	if len(hourly) != 3 {
		t.Fatalf("0 * * * * fired %v", hourly)
	}
	for i := range want {
		if !hourly[i].Equal(want[i]) {
			t.Errorf("0 * * * * fired %v, want %v", hourly, want)
		}
	}
}

func TestStopWaitsForRunningCallback(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	fc := cron.NewFakeClock(utc("2027-03-01T10:00:00Z"))
	s := New(func(int64, time.Time) { close(entered); <-release }, cron.WithClock(fc))
	s.Set(1, "0 11 * * *", "UTC")
	s.Start()
	fc.BlockUntil(1)
	step(fc, time.Hour)
	<-entered
	stopped := make(chan struct{})
	go func() { s.Stop(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("Stop returned while a callback was running")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return")
	}
}

func TestNothingFiresAfterStop(t *testing.T) {
	s, fc, r := start(t, utc("2027-03-01T10:00:00Z"))
	s.Set(1, "0 * * * *", "UTC")
	s.Start()
	fc.BlockUntil(1)
	s.Stop()
	fc.Advance(5 * time.Hour)
	if err := s.Set(1, "0 * * * *", "UTC"); err != nil { // Set after Stop must not panic or hang
		t.Fatal(err)
	}
	wantFires(t, r.fires())
}

func TestStopWithoutStart(t *testing.T) {
	s, _, _ := start(t, utc("2027-03-01T10:00:00Z"))
	done := make(chan struct{})
	go func() { s.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop hung")
	}
}

func TestPanicInCallbackIsContained(t *testing.T) {
	fc := cron.NewFakeClock(utc("2027-03-01T10:00:00Z"))
	done := make(chan struct{}, 2)
	s := New(func(id int64, at time.Time) {
		defer func() { done <- struct{}{} }()
		if id == 1 {
			panic("boom")
		}
	}, cron.WithClock(fc))
	s.Set(1, "0 11 * * *", "UTC")
	s.Set(2, "0 11 * * *", "UTC")
	s.Start()
	fc.BlockUntil(1)
	step(fc, time.Hour)
	s.Stop()
	if len(done) != 2 {
		t.Fatalf("callbacks completed = %d, want 2", len(done))
	}
}

func TestConcurrentSetAndRemove(t *testing.T) {
	s, fc, _ := start(t, utc("2027-03-01T10:00:00Z"))
	s.Start()
	fc.BlockUntil(1)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				id := int64(i % 5)
				if err := s.Set(id, "0 * * * *", "UTC"); err != nil {
					t.Error(err)
				}
				s.Remove(id)
			}
		}()
	}
	wg.Wait()
	s.Stop()
}
