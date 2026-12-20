package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jshvn/dispatch/schedules"
)

var twiceADay = schedules.Job{Repo: "jshvn/twice-a-day", File: "sync.yml", Slots: schedules.S11 | schedules.S23}

// sim is GitHub and the time of a tick for the real client, with the times of main.go:
// githubBudget for a tick, and 30 s for one request. It uses no network, and it does not
// wait: a request and a sleep move clock.
//
// runs gives the answer of the runs endpoint for a job id. For a job id that runs does not
// contain, GitHub accepts the request and sends nothing. posts is each workflow start that
// got to GitHub, and after is the time from the start of the tick to that workflow start.
type sim struct {
	clock, start, limit time.Time
	runs                map[string]string
	posts               []string
	after               []time.Duration
}

func (s *sim) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	answer := func(status int, body string) (*http.Response, error) {
		s.clock = s.clock.Add(300 * time.Millisecond)
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	id := func(suffix string) string {
		p := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/"), suffix)
		return strings.Replace(p, "/actions/workflows/", "/", 1)
	}
	switch p := r.URL.Path; {
	case p == "/users/jshvn/installation":
		return answer(200, `{"id":42}`)
	case strings.HasSuffix(p, "/access_tokens"):
		return answer(201, `{"token":"ghs_test"}`)
	case strings.HasSuffix(p, "/dispatches"):
		s.posts = append(s.posts, id("/dispatches"))
		s.after = append(s.after, s.clock.Sub(s.start))
		return answer(204, "")
	case strings.HasSuffix(p, "/runs"):
		if body, ok := s.runs[id("/runs")]; ok {
			return answer(200, body)
		}
		// The request stops at the 30 s of the HTTP client, or at the end of the time of the
		// tick.
		wait := 30 * time.Second
		if left := s.limit.Sub(s.clock); left < wait {
			wait = left
		}
		s.clock = s.clock.Add(wait)
		return nil, context.DeadlineExceeded
	}
	return answer(404, "")
}

// simCtx is the context of run in main.go: it ends githubBudget after the start of the tick,
// by the clock of sim. Deadline gives the time that is left, from the real clock, because
// Tick and the client compare the deadline with the real clock.
type simCtx struct {
	context.Context
	s *sim
}

func (c simCtx) Deadline() (time.Time, bool) { return time.Now().Add(c.s.limit.Sub(c.s.clock)), true }

func (c simCtx) Err() error {
	if c.s.clock.Before(c.s.limit) {
		return nil
	}
	return context.DeadlineExceeded
}

func (c simCtx) Done() <-chan struct{} {
	if c.Err() == nil {
		return nil
	}
	done := make(chan struct{})
	close(done)
	return done
}

// tick is one start of the binary at the time at: a new client with no token, and all of
// githubBudget.
func (s *sim) tick(dir string, jobs []schedules.Job, at string) string {
	s.clock = utc(at)
	s.start, s.limit = s.clock, s.clock.Add(githubBudget)
	g := &GitHub{
		API: "https://api.github.com", AppID: "123", Owner: "jshvn", Key: testKey, HTTP: &http.Client{Transport: s},
		Sleep: func(d time.Duration) { s.clock = s.clock.Add(d) }, Now: time.Now,
	}
	var out bytes.Buffer
	Tick(simCtx{context.Background(), s}, dir, jobs, s.clock, g, false, &Log{Out: &out, Err: &out})
	return "tick at " + at + ":\n" + out.String()
}

func lastRun(at string) string {
	return `{"total_count":1,"workflow_runs":[{"created_at":"` + at + `"}]}`
}

// After a boot, GitHub gives no answer about the runs of hourly, and it answers for twice-a-day.
// The request for hourly must not use the time of the tick: twice-a-day, which has no run for
// slot 11:42, starts at the first tick.
func TestJobWithNoAnswerDoesNotStopADifferentJob(t *testing.T) {
	dir := t.TempDir()
	s := &sim{runs: map[string]string{twiceADay.ID(): lastRun("2026-09-20T23:42:06Z")}}
	jobs := []schedules.Job{hourly, twiceADay}
	out := s.tick(dir, jobs, "2026-09-21T11:42:03Z")
	if strings.Join(s.posts, " ") != twiceADay.ID() {
		t.Fatalf("workflow starts %v after the first tick; want one for %s\n%s", s.posts, twiceADay.ID(), out)
	}
	out += s.tick(dir, jobs, "2026-09-21T11:47:03Z") + s.tick(dir, jobs, "2026-09-21T11:52:03Z")
	if len(s.posts) != 1 {
		t.Errorf("workflow starts %v; want no second start\n%s", s.posts, out)
	}
}

// hourly has its state, and twice-a-day stays unknown because GitHub gives no answer about its
// runs. Each slot of hourly must start at once: the tick dispatches the jobs of the state
// before it asks about twice-a-day.
func TestJobOfTheStateStartsBeforeTheQuestions(t *testing.T) {
	dir := t.TempDir()
	s := &sim{runs: map[string]string{hourly.ID(): lastRun("2026-09-21T10:42:05Z")}}
	jobs := []schedules.Job{hourly, twiceADay}
	out := s.tick(dir, jobs, "2026-09-21T11:42:03Z")
	out += s.tick(dir, jobs, "2026-09-21T11:47:03Z")
	out += s.tick(dir, jobs, "2026-09-21T12:42:03Z")
	if strings.Join(s.posts, " ") != hourly.ID()+" "+hourly.ID() {
		t.Fatalf("workflow starts %v; want two for %s, for slots 11:42 and 12:42\n%s", s.posts, hourly.ID(), out)
	}
	if s.after[1] > 5*time.Second {
		t.Errorf("the start for slot 12:42 came %s after the start of the tick; the question about %s made it late\n%s", s.after[1], twiceADay.ID(), out)
	}
}

// Five jobs are unknown. GitHub gives no answer for four of them, and each such request
// uses 30 s. The first job must be a different one at each tick: with the same sequence at
// each tick, the time of the tick ends before the question about the fifth job.
func TestQuestionsStartAtADifferentJobAtEachTick(t *testing.T) {
	dir := t.TempDir()
	var jobs []schedules.Job
	for _, name := range []string{"a", "b", "c", "d"} {
		jobs = append(jobs, schedules.Job{Repo: "jshvn/" + name, File: "sync.yml", Slots: schedules.Hourly})
	}
	jobs = append(jobs, hourly)
	s := &sim{runs: map[string]string{hourly.ID(): lastRun("2026-09-21T10:42:05Z")}}
	var out string
	for _, at := range []string{"11:42:03", "11:47:03", "11:52:03", "11:57:03", "12:02:03", "12:07:03"} {
		out += s.tick(dir, jobs, "2026-09-21T"+at+"Z")
	}
	if strings.Join(s.posts, " ") != hourly.ID() {
		t.Errorf("workflow starts %v after six ticks; want one for %s\n%s", s.posts, hourly.ID(), out)
	}
}

// The questions about three jobs get no answer and use 90 s of the tick. Less than
// dispatchTime is left. The tick must not record the slot of hourly: a workflow start with no
// time loses the slot. The tick keeps the answer of GitHub, and the next tick starts hourly.
func TestTickWithLittleTimeRecordsNoSlot(t *testing.T) {
	dir := t.TempDir()
	jobs := []schedules.Job{
		{Repo: "jshvn/a", File: "sync.yml", Slots: schedules.Hourly},
		{Repo: "jshvn/b", File: "sync.yml", Slots: schedules.Hourly},
		{Repo: "jshvn/c", File: "sync.yml", Slots: schedules.Hourly},
		hourly,
	}
	s := &sim{runs: map[string]string{hourly.ID(): lastRun("2026-09-21T10:42:05Z")}}
	out := s.tick(dir, jobs, "2026-09-21T11:42:03Z")
	state, _ := LoadState(dir)
	if len(s.posts) != 0 || !state[hourly.ID()].Equal(utc("2026-09-21T10:42:00Z")) {
		t.Fatalf("workflow starts %v, state %v; want no start, and slot 10:42 from GitHub for %s\n%s", s.posts, state, hourly.ID(), out)
	}
	out += s.tick(dir, jobs, "2026-09-21T11:47:03Z")
	if strings.Join(s.posts, " ") != hourly.ID() || s.after[0] > 5*time.Second {
		t.Errorf("workflow starts %v after %v; want %s at the start of the second tick\n%s", s.posts, s.after, hourly.ID(), out)
	}
}

// slowToken is sim with a token that does not come at once: GitHub answers
// the first fails installation requests with a 503.
type slowToken struct {
	s     *sim
	fails int
}

func (f *slowToken) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/installation") && f.fails > 0 {
		f.fails--
		f.s.clock = f.s.clock.Add(300 * time.Millisecond)
		return &http.Response{StatusCode: 503, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	}
	return f.s.RoundTrip(r)
}

// The token request gets three 503s and the retry after 40 s succeeds: 70 s of the tick gone,
// 49 s left, and one workflow start takes 30 s at most. The tick must start the job. With
// dispatchTime at a minute it starts nothing, and the token's last retry is wasted: 70 s
// plus dispatchTime is more than githubBudget.
func TestTokenFromTheLastRetryStartsTheJob(t *testing.T) {
	dir := t.TempDir()
	must(t, SaveState(dir, State{hourly.ID(): utc("2026-09-21T10:42:00Z")}))
	s := &sim{}
	s.clock = utc("2026-09-21T11:42:03Z")
	s.start, s.limit = s.clock, s.clock.Add(githubBudget)
	g := &GitHub{
		API: "https://api.github.com", AppID: "123", Owner: "jshvn", Key: testKey, HTTP: &http.Client{Transport: &slowToken{s, 3}},
		Sleep: func(d time.Duration) { s.clock = s.clock.Add(d) }, Now: time.Now,
	}
	var out bytes.Buffer
	Tick(simCtx{context.Background(), s}, dir, []schedules.Job{hourly}, s.clock, g, false, &Log{Out: &out, Err: &out})
	if strings.Join(s.posts, " ") != hourly.ID() {
		t.Errorf("workflow starts %v, with %s of the tick left; want one for %s\n%s", s.posts, s.limit.Sub(s.clock), hourly.ID(), out.String())
	}
}

// After a boot GitHub answers for the hourly job at once and never for two others. Those two
// requests take 60 s and leave 59 s. The tick must start the hourly job: GitHub answered for
// it in the first second. With dispatchTime at a minute it starts five minutes late.
func TestTwoJobsWithNoAnswerDoNotMakeAnAnsweredJobLate(t *testing.T) {
	dir := t.TempDir()
	jobs := []schedules.Job{
		hourly,
		{Repo: "jshvn/a", File: "sync.yml", Slots: schedules.Hourly},
		{Repo: "jshvn/b", File: "sync.yml", Slots: schedules.Hourly},
	}
	s := &sim{runs: map[string]string{hourly.ID(): lastRun("2026-09-21T10:42:05Z")}}
	out := s.tick(dir, jobs, "2026-09-21T11:42:03Z")
	if strings.Join(s.posts, " ") != hourly.ID() {
		t.Errorf("workflow starts %v, with %s of the tick left; want one for %s at this tick\n%s", s.posts, s.limit.Sub(s.clock), hourly.ID(), out)
	}
}
