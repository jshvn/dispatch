package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/jshvn/dispatch/schedules"
)

// stateFile holds, per job id, the last slot that job was fired for.
const stateFile = "state.json"

// clockSkew is how far the host's clock may run ahead of GitHub's. A run carries GitHub's
// time; one stamped up to this long before a slot is due still counts for that slot, so a
// fast host clock cannot fire a slot twice.
const clockSkew = time.Minute

// tickInterval is the timer's interval in module.nix.
const tickInterval = 5 * time.Minute

// dispatchTime is the least time a tick must have left when it records its slots. The token
// and the questions to GitHub spend the same time as the dispatches, and a dispatch that
// runs out of it after its slot is recorded loses the slot. A tick with less fires nothing
// and leaves the slots to the next one. It is one request's 30 s and a margin: any more and
// the token's last retry could never lead to a dispatch.
const dispatchTime = 35 * time.Second

// State maps a job id to the last slot fired for it, in UTC. The zero time means GitHub has
// no run for the job. A job with no entry is unknown: its last run has not been looked up,
// and Tick asks GitHub.
type State map[string]time.Time

// LoadState reads dir's state file. A missing file is empty state, every job unknown: the
// first tick after a boot. Anything unreadable or malformed is an error, never empty state:
// a record that cannot be read is not one to carry on from.
func LoadState(dir string) (State, error) {
	b, err := os.ReadFile(filepath.Join(dir, stateFile))
	if errors.Is(err, os.ErrNotExist) {
		return State{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read state: %w", err)
	}
	var s State
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("state file %s is corrupt: %w", filepath.Join(dir, stateFile), err)
	}
	if s == nil { // `null` parses; it is not a missing file, and must not act like one
		return nil, fmt.Errorf("state file %s holds no object", filepath.Join(dir, stateFile))
	}
	return s, nil
}

// SaveState replaces dir's state file atomically: a crash leaves the old file or the new
// one, never half of either.
func SaveState(dir string, s State) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, stateFile+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, stateFile)); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Fire is one job due for one slot.
type Fire struct {
	Job  schedules.Job
	Slot time.Time
}

// Plan returns the jobs due at now: those whose latest slot, its jitter passed, is after
// the one recorded. However many slots a job missed, it is due once, for the latest. An
// unknown job is never due.
func Plan(jobs []schedules.Job, s State, now time.Time) (fires []Fire, warnings []string) {
	for _, j := range jobs {
		due, ok := j.Due(now)
		last, seen := s[j.ID()]
		switch {
		case !ok || !seen:
		case due.After(last):
			fires = append(fires, Fire{j, due})
		case last.After(due):
			warnings = append(warnings, fmt.Sprintf(
				"%s: state records slot %s, after the latest slot %s; is the clock behind? not firing",
				j.ID(), stamp(last), stamp(due)))
		}
	}
	return fires, warnings
}

// slotOf is the slot a run of j counts for: the latest one whose wait had passed no more
// than clockSkew after GitHub created the run.
func slotOf(j schedules.Job, created time.Time) time.Time {
	slot, _ := j.Due(created.Add(clockSkew))
	return slot
}

// next is the state to write before dispatching fires: every current job's entry, with the
// fired slots recorded. Entries for jobs no longer registered are dropped.
func next(jobs []schedules.Job, s State, fires []Fire) State {
	n := State{}
	for _, j := range jobs {
		if t, ok := s[j.ID()]; ok {
			n[j.ID()] = t
		}
	}
	for _, f := range fires {
		n[f.Job.ID()] = f.Slot
	}
	return n
}

// Dispatcher starts workflow runs and reads a workflow's last one. Prepare does everything
// that starts nothing (credentials), so its failure can leave the slots unrecorded. LastRun
// is when GitHub created the newest run a dispatch started, found false when there is none.
// Dispatch starts one run.
type Dispatcher interface {
	Prepare(ctx context.Context) error
	LastRun(ctx context.Context, repo, file string) (created time.Time, found bool, err error)
	Dispatch(ctx context.Context, repo, file string) error
}

// Tick is one run of the timer: lock, load, plan, record, dispatch, then ask. Every failure
// goes to log; the caller reads log.Errors() for the exit code and the ping.
//
// The slots are recorded before anything is dispatched, so a crash or a failed dispatch
// loses that slot rather than repeating it: at most once per slot. Prepare comes before the
// record, so a GitHub or network outage before any run could start costs five minutes, not
// the slot.
//
// The state lives in dir, which is in memory, so a disk that stalls cannot make a dispatch
// late. A boot empties dir and leaves every job unknown; Tick asks GitHub for each unknown
// job's last run and records the slot it counts for, so a boot never fires a slot that
// already has a run. A job GitHub does not answer for stays unknown and does not fire.
//
// The jobs the state holds are dispatched first and the unknown ones asked about after, so
// a slow answer about one job cannot make another late.
//
// A dry run writes and dispatches nothing, and asks GitHub only when d is not nil.
func Tick(ctx context.Context, dir string, jobs []schedules.Job, now time.Time, d Dispatcher, dryRun bool, log *Log) {
	unlock, err := lock(dir)
	if err != nil {
		log.Error("%v", err)
		return
	}
	defer unlock()

	s, err := LoadState(dir)
	if err != nil {
		log.Error("%v; nothing fired, and nothing will until it is repaired or removed by hand", err)
		return
	}
	if dryRun {
		if d != nil {
			ask(ctx, jobs, s, now, d, log)
		}
		report(jobs, s, now, log)
		return
	}
	s = fire(ctx, dir, jobs, jobs, s, now, d, log)
	learned := ask(ctx, jobs, s, now, d, log)
	if len(learned) == 0 {
		return
	}
	s = next(jobs, s, nil)
	if err := SaveState(dir, s); err != nil {
		log.Error("save state: %v; nothing fired", err)
		return
	}
	fire(ctx, dir, jobs, learned, s, now, d, log)
}

// fire dispatches every job in due that Plan returns for now: mint the token, check the
// tick has time, record the slots, dispatch. It returns the state as recorded. jobs is the
// whole list, for the state.
func fire(ctx context.Context, dir string, jobs, due []schedules.Job, s State, now time.Time, d Dispatcher, log *Log) State {
	fires, warnings := Plan(due, s, now)
	for _, w := range warnings {
		log.Warn("%s", w)
	}
	if len(fires) == 0 {
		return s
	}
	err := d.Prepare(ctx)
	if dl, ok := ctx.Deadline(); err == nil && ok && time.Until(dl) < dispatchTime {
		err = fmt.Errorf("less than %s of this tick's time is left", dispatchTime)
	}
	if err != nil {
		log.Error("%v; nothing fired or recorded, the next tick tries again", err)
		return s
	}
	n := next(jobs, s, fires)
	if err := SaveState(dir, n); err != nil {
		log.Error("save state: %v; nothing fired", err)
		return s
	}
	for _, f := range fires {
		if err := d.Dispatch(ctx, f.Job.Repo, f.Job.File); err != nil {
			log.Error("dispatch %s for slot %s: %v; that slot is lost", f.Job.ID(), stamp(f.Slot), err)
			continue
		}
		log.Info("fired %s for slot %s", f.Job.ID(), stamp(f.Slot))
	}
	return n
}

// ask asks GitHub for each unknown job's last run and puts the slot it counts for in s. It
// returns the jobs GitHub answered for; the rest stay unknown.
//
// One request per job and no retry: the next tick asks again. The job asked first changes
// every tick, so one that gets no answer cannot keep the jobs after it from being asked.
func ask(ctx context.Context, jobs []schedules.Job, s State, now time.Time, d Dispatcher, log *Log) (learned []schedules.Job) {
	var unknown []schedules.Job
	for _, j := range jobs {
		if _, ok := s[j.ID()]; !ok {
			unknown = append(unknown, j)
		}
	}
	if len(unknown) == 0 || ctx.Err() != nil {
		return nil
	}
	if err := d.Prepare(ctx); err != nil {
		log.Error("%v; GitHub got no question about %d unknown jobs, the next tick tries again", err, len(unknown))
		return nil
	}
	first := int(now.Unix()/int64(tickInterval/time.Second)) % len(unknown)
	for i := range unknown {
		j := unknown[(first+i)%len(unknown)]
		if ctx.Err() != nil {
			break
		}
		created, found, err := d.LastRun(ctx, j.Repo, j.File)
		if err != nil {
			log.Error("last run of %s: %v; it does not start at this tick, and the next tick asks again", j.ID(), err)
			continue
		}
		s[j.ID()] = time.Time{}
		if found {
			s[j.ID()] = slotOf(j, created)
		}
		learned = append(learned, j)
		log.Info("asked GitHub for %s: last fired %s", j.ID(), lastFired(s, j))
	}
	return learned
}

// report prints what a dry run found: every job that is due, and every unknown one.
func report(jobs []schedules.Job, s State, now time.Time, log *Log) {
	fires, warnings := Plan(jobs, s, now)
	for _, w := range warnings {
		log.Warn("%s", w)
	}
	for _, f := range fires {
		log.Info("due %s for slot %s (last fired %s)", f.Job.ID(), stamp(f.Slot), lastFired(s, f.Job))
	}
	unknown := 0
	for _, j := range jobs {
		if _, ok := s[j.ID()]; !ok {
			unknown++
			log.Info("unknown %s: no recorded slot, a tick asks GitHub for its last run", j.ID())
		}
	}
	if len(fires) == 0 && unknown == 0 {
		log.Info("nothing due")
	}
}

// lock takes an exclusive flock on dir itself. systemd already refuses to start a oneshot
// that is still running; this covers the binary run by hand beside it.
func lock(dir string) (func(), error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("open state directory: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock %s: another tick holds it: %w", dir, err)
	}
	return func() { f.Close() }, nil
}

func stamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04Z") }

func lastFired(s State, j schedules.Job) string {
	if t, ok := s[j.ID()]; ok && !t.IsZero() {
		return stamp(t)
	}
	return "never"
}

// Log writes to the journal through stdout and stderr, and keeps the errors for the ping.
// Under systemd (JOURNAL_STREAM set) lines carry the sd-daemon priority prefix, so
// `journalctl -p err` finds the errors.
type Log struct {
	Out, Err io.Writer
	Journal  bool
	errs     []string
}

func (l *Log) Info(format string, a ...any) { fmt.Fprintf(l.Out, format+"\n", a...) }

func (l *Log) Warn(format string, a ...any) { l.write(l.Err, "<4>", format, a...) }

func (l *Log) Error(format string, a ...any) {
	l.errs = append(l.errs, fmt.Sprintf(format, a...))
	l.write(l.Err, "<3>", format, a...)
}

func (l *Log) write(w io.Writer, prio, format string, a ...any) {
	if !l.Journal {
		prio = ""
	}
	fmt.Fprintf(w, prio+format+"\n", a...)
}

// Errors is every error logged so far.
func (l *Log) Errors() []string { return l.errs }
