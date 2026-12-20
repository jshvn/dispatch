package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jshvn/dispatch/schedules"
)

var (
	hourly  = schedules.Job{Repo: "jshvn/hourly", File: "sync.yml", Slots: schedules.Hourly}
	evening = schedules.Job{Repo: "jshvn/evening", File: "sync.yml", Slots: schedules.Evening}
)

func utc(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

// fake is GitHub for a tick. It records each dispatch, reads the state file as it stood at
// that moment, and fails the jobs named in fail. Prepare returns prepErr. LastRun answers
// from runs, or fails for the jobs named in lookFail. A dispatch that succeeds adds a run,
// three seconds after now.
type fake struct {
	dir      string
	now      time.Time
	fail     map[string]bool
	lookFail map[string]bool
	prepErr  error
	prepared int
	calls    []string
	looked   []string
	seen     []State
	runs     map[string]time.Time
}

func (f *fake) Prepare(context.Context) error {
	f.prepared++
	return f.prepErr
}

func (f *fake) LastRun(_ context.Context, repo, file string) (time.Time, bool, error) {
	id := repo + "/" + file
	f.looked = append(f.looked, id)
	if f.lookFail[id] {
		return time.Time{}, false, errors.New("503")
	}
	t, ok := f.runs[id]
	return t, ok, nil
}

func (f *fake) Dispatch(_ context.Context, repo, file string) error {
	id := repo + "/" + file
	f.calls = append(f.calls, id)
	s, err := LoadState(f.dir)
	if err != nil {
		return err
	}
	f.seen = append(f.seen, s)
	if f.fail[id] {
		return errors.New("boom")
	}
	if f.runs == nil {
		f.runs = map[string]time.Time{}
	}
	f.runs[id] = f.now.Add(3 * time.Second)
	return nil
}

func tick(t *testing.T, dir string, jobs []schedules.Job, now string, d Dispatcher, dry bool) (*Log, string) {
	t.Helper()
	var out bytes.Buffer
	log := &Log{Out: &out, Err: &out}
	if f, ok := d.(*fake); ok {
		f.now = utc(now)
	}
	Tick(context.Background(), dir, jobs, utc(now), d, dry, log)
	return log, out.String()
}

// boot removes the state, as a boot of the host does: the state directory is in memory.
func boot(t *testing.T, dir string) {
	t.Helper()
	must(t, os.Remove(filepath.Join(dir, stateFile)))
}

func TestBootDoesNotStartASlotThatHasARun(t *testing.T) {
	dir := t.TempDir()
	jobs := []schedules.Job{hourly}
	f := &fake{dir: dir, runs: map[string]time.Time{hourly.ID(): utc("2026-09-21T12:42:14Z")}}
	log, _ := tick(t, dir, jobs, "2026-09-21T12:50:00Z", f, false)
	if len(f.calls) != 0 || len(log.Errors()) != 0 {
		t.Fatalf("calls %v, errors %v; GitHub has a run for slot 12:42, so nothing is due", f.calls, log.Errors())
	}
	if s, _ := LoadState(dir); !s[hourly.ID()].Equal(utc("2026-09-21T12:42:00Z")) {
		t.Errorf("state %v; want the slot of the run, 12:42", s)
	}
	tick(t, dir, jobs, "2026-09-21T12:57:00Z", f, false)
	if len(f.looked) != 1 {
		t.Errorf("asked %v; a job with a recorded slot must not ask GitHub again", f.looked)
	}
	tick(t, dir, jobs, "2026-09-21T13:42:10Z", f, false)
	if len(f.calls) != 1 {
		t.Fatalf("calls %v; want one dispatch for slot 13:42", f.calls)
	}
	boot(t, dir)
	tick(t, dir, jobs, "2026-09-21T13:47:00Z", f, false)
	if len(f.calls) != 1 {
		t.Errorf("calls %v; a boot after the dispatch started slot 13:42 again", f.calls)
	}
}

func TestBootStartsASlotThatHasNoRun(t *testing.T) {
	dir := t.TempDir()
	f := &fake{dir: dir, runs: map[string]time.Time{hourly.ID(): utc("2026-09-21T11:42:10Z")}}
	tick(t, dir, []schedules.Job{hourly, evening}, "2026-09-21T12:50:00Z", f, false)
	sort.Strings(f.calls)
	if strings.Join(f.calls, " ") != evening.ID()+" "+hourly.ID() {
		t.Fatalf("calls %v; want hourly for slot 12:42, and evening, which has no run", f.calls)
	}
	s, _ := LoadState(dir)
	if !s[hourly.ID()].Equal(utc("2026-09-21T12:42:00Z")) || !s[evening.ID()].Equal(utc("2026-09-21T05:42:00Z")) {
		t.Errorf("state %v; want the two dispatched slots", s)
	}
}

func TestJobWithNoAnswerFromGitHubStaysUnknown(t *testing.T) {
	dir := t.TempDir()
	jobs := []schedules.Job{hourly, evening}
	f := &fake{dir: dir, lookFail: map[string]bool{hourly.ID(): true}}
	log, _ := tick(t, dir, jobs, "2026-09-21T12:50:00Z", f, false)
	if strings.Join(f.calls, " ") != evening.ID() {
		t.Fatalf("calls %v; want only evening, because GitHub gave no answer for hourly", f.calls)
	}
	if errs := log.Errors(); len(errs) != 1 || !strings.Contains(errs[0], hourly.ID()) {
		t.Errorf("errors %v; want one that names %s", errs, hourly.ID())
	}
	if s, _ := LoadState(dir); len(s) != 1 || s[evening.ID()].IsZero() {
		t.Errorf("state %v; want an entry for evening and no entry for hourly", s)
	}
	// The next tick asks again; GitHub now has a run for the slot, so hourly does not fire.
	f.lookFail = nil
	f.runs[hourly.ID()] = utc("2026-09-21T12:42:09Z")
	tick(t, dir, jobs, "2026-09-21T12:55:00Z", f, false)
	if len(f.calls) != 1 || len(f.looked) != 3 || f.looked[2] != hourly.ID() {
		t.Errorf("calls %v, asked %v; want no new dispatch and one more question, for hourly", f.calls, f.looked)
	}
}

func TestRunCloseBeforeASlotCountsForThatSlot(t *testing.T) {
	for _, c := range []struct {
		created string
		calls   int
	}{
		{"2026-09-21T12:41:30Z", 0}, // 30 seconds before the slot: the two clocks can differ by that
		{"2026-09-21T12:40:30Z", 1}, // 90 seconds before the slot: a run for slot 11:42
	} {
		dir := t.TempDir()
		f := &fake{dir: dir, runs: map[string]time.Time{hourly.ID(): utc(c.created)}}
		tick(t, dir, []schedules.Job{hourly}, "2026-09-21T12:42:10Z", f, false)
		if len(f.calls) != c.calls {
			t.Errorf("last run at %s: calls %v, want %d", c.created, f.calls, c.calls)
		}
	}
}

func TestRunFromTheFutureStartsNothing(t *testing.T) {
	dir := t.TempDir()
	f := &fake{dir: dir, runs: map[string]time.Time{hourly.ID(): utc("2026-09-21T14:42:10Z")}}
	log, out := tick(t, dir, []schedules.Job{hourly}, "2026-09-21T12:45:00Z", f, false)
	if len(f.calls) != 0 || len(log.Errors()) != 0 || !strings.Contains(out, "clock") {
		t.Errorf("calls %v, errors %v, output %q; want a clock warning and nothing else", f.calls, log.Errors(), out)
	}
}

func TestCatchUpFiresOnceForTheLatestSlot(t *testing.T) {
	dir := t.TempDir()
	must(t, SaveState(dir, State{hourly.ID(): utc("2026-09-21T02:42:00Z")}))
	f := &fake{dir: dir}
	log, _ := tick(t, dir, []schedules.Job{hourly}, "2026-09-21T12:50:00Z", f, false)
	if len(log.Errors()) != 0 || len(f.calls) != 1 {
		t.Fatalf("ten missed slots: calls %v, errors %v; want one call, no errors", f.calls, log.Errors())
	}
	s, _ := LoadState(dir)
	if !s[hourly.ID()].Equal(utc("2026-09-21T12:42:00Z")) {
		t.Errorf("recorded %v, want the latest slot 12:42", s[hourly.ID()])
	}
}

func TestSameSlotNeverFiresTwice(t *testing.T) {
	dir := t.TempDir()
	f := &fake{dir: dir}
	tick(t, dir, []schedules.Job{hourly}, "2026-09-21T12:42:30Z", f, false)
	tick(t, dir, []schedules.Job{hourly}, "2026-09-21T12:57:00Z", f, false)
	if len(f.calls) != 1 {
		t.Errorf("calls %v; want one dispatch for slot 12:42", f.calls)
	}
}

func TestSlotIsRecordedBeforeTheDispatch(t *testing.T) {
	dir := t.TempDir()
	f := &fake{dir: dir, fail: map[string]bool{hourly.ID(): true}}
	log, _ := tick(t, dir, []schedules.Job{hourly, evening}, "2026-09-21T12:45:00Z", f, false)
	if len(f.seen) != 2 {
		t.Fatalf("calls %v; want both jobs dispatched though the first failed", f.calls)
	}
	for _, s := range f.seen {
		if !s[hourly.ID()].Equal(utc("2026-09-21T12:42:00Z")) || !s[evening.ID()].Equal(utc("2026-09-21T05:42:00Z")) {
			t.Errorf("state during dispatch %v; want both slots already recorded", s)
		}
	}
	if errs := log.Errors(); len(errs) != 1 || !strings.Contains(errs[0], hourly.ID()) {
		t.Errorf("errors %v; want one naming %s", errs, hourly.ID())
	}
	f.fail = nil
	tick(t, dir, []schedules.Job{hourly, evening}, "2026-09-21T12:50:00Z", f, false)
	if len(f.calls) != 2 {
		t.Errorf("calls %v; a failed dispatch's slot must not be retried", f.calls)
	}
}

func TestPrepareFailureRecordsNothing(t *testing.T) {
	dir := t.TempDir()
	f := &fake{dir: dir, prepErr: errors.New("installation token: 503")}
	log, _ := tick(t, dir, []schedules.Job{hourly}, "2026-09-21T12:45:00Z", f, false)
	if len(f.calls) != 0 || len(log.Errors()) != 1 {
		t.Errorf("calls %v, errors %v; want no dispatch and one error", f.calls, log.Errors())
	}
	if _, err := os.Stat(filepath.Join(dir, stateFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("a failed prepare recorded the slot")
	}
	f.prepErr = nil
	tick(t, dir, []schedules.Job{hourly}, "2026-09-21T12:50:00Z", f, false)
	if len(f.calls) != 1 {
		t.Errorf("calls %v; the next tick must fire the slot the failed prepare left", f.calls)
	}
}

// A job the state holds is due and GitHub gives no token: the slot must stay unrecorded,
// for the next tick to fire.
func TestPrepareFailureKeepsTheSlotOfAJobOfTheState(t *testing.T) {
	dir := t.TempDir()
	must(t, SaveState(dir, State{hourly.ID(): utc("2026-09-21T11:42:00Z")}))
	f := &fake{dir: dir, prepErr: errors.New("installation token: 503")}
	log, _ := tick(t, dir, []schedules.Job{hourly}, "2026-09-21T12:45:00Z", f, false)
	if s, _ := LoadState(dir); len(f.calls) != 0 || len(log.Errors()) != 1 || !s[hourly.ID()].Equal(utc("2026-09-21T11:42:00Z")) {
		t.Fatalf("calls %v, errors %v, state %v; want no dispatch, one error, and slot 11:42 in the state", f.calls, log.Errors(), s)
	}
	f.prepErr = nil
	tick(t, dir, []schedules.Job{hourly}, "2026-09-21T12:50:00Z", f, false)
	if len(f.calls) != 1 {
		t.Errorf("calls %v; the next tick must dispatch slot 12:42", f.calls)
	}
}

func TestNothingDuePreparesNothing(t *testing.T) {
	dir := t.TempDir()
	must(t, SaveState(dir, State{hourly.ID(): utc("2026-09-21T12:42:00Z")}))
	f := &fake{dir: dir}
	tick(t, dir, []schedules.Job{hourly}, "2026-09-21T12:50:00Z", f, false)
	if f.prepared != 0 {
		t.Error("a tick with nothing due minted a token")
	}
}

func TestCorruptStateFiresNothing(t *testing.T) {
	for _, bad := range []string{"{not json", "null", ""} {
		dir := t.TempDir()
		must(t, os.WriteFile(filepath.Join(dir, stateFile), []byte(bad), 0o600))
		f := &fake{dir: dir}
		log, _ := tick(t, dir, []schedules.Job{hourly}, "2026-09-21T12:45:00Z", f, false)
		if len(f.calls) != 0 || len(log.Errors()) != 1 {
			t.Errorf("state %q: calls %v, errors %v; want no calls and one error", bad, f.calls, log.Errors())
		}
		b, _ := os.ReadFile(filepath.Join(dir, stateFile))
		if string(b) != bad {
			t.Errorf("state %q: a corrupt state file must be left as it was", bad)
		}
	}
}

func TestClockBehindStateWarnsAndSkips(t *testing.T) {
	dir := t.TempDir()
	must(t, SaveState(dir, State{hourly.ID(): utc("2026-09-21T14:42:00Z")}))
	f := &fake{dir: dir}
	log, out := tick(t, dir, []schedules.Job{hourly}, "2026-09-21T12:45:00Z", f, false)
	if len(f.calls) != 0 || len(log.Errors()) != 0 || !strings.Contains(out, "clock") {
		t.Errorf("calls %v, errors %v, output %q; want a clock warning and nothing else", f.calls, log.Errors(), out)
	}
}

func TestRemovedJobIsDroppedFromState(t *testing.T) {
	dir := t.TempDir()
	must(t, SaveState(dir, State{"jshvn/gone/sync.yml": utc("2026-09-01T00:42:00Z")}))
	tick(t, dir, []schedules.Job{hourly}, "2026-09-21T12:45:00Z", &fake{dir: dir}, false)
	s, _ := LoadState(dir)
	if _, ok := s["jshvn/gone/sync.yml"]; ok || len(s) != 1 {
		t.Errorf("state %v; want only %s", s, hourly.ID())
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	dir := t.TempDir()
	f := &fake{dir: dir}
	_, out := tick(t, dir, []schedules.Job{hourly}, "2026-09-21T12:45:00Z", f, true)
	if len(f.calls) != 0 || !strings.Contains(out, hourly.ID()) {
		t.Errorf("calls %v, output %q; want the due job printed and nothing dispatched", f.calls, out)
	}
	if _, err := os.Stat(filepath.Join(dir, stateFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("a dry run wrote the state file")
	}
	// Without credentials main.go hands a dry run no Dispatcher, and the job is unknown.
	if _, out := tick(t, dir, []schedules.Job{hourly}, "2026-09-21T12:45:00Z", nil, true); !strings.Contains(out, "unknown "+hourly.ID()) {
		t.Errorf("output %q; want the unknown job", out)
	}
	// With one it asks GitHub; a run for the slot means nothing is due.
	f.runs = map[string]time.Time{hourly.ID(): utc("2026-09-21T12:42:05Z")}
	_, out = tick(t, dir, []schedules.Job{hourly}, "2026-09-21T12:45:00Z", f, true)
	if len(f.calls) != 0 || !strings.Contains(out, "nothing due") {
		t.Errorf("calls %v, output %q; want nothing due and nothing dispatched", f.calls, out)
	}
	if _, err := os.Stat(filepath.Join(dir, stateFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("a dry run recorded what GitHub answered")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
