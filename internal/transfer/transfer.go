// Package transfer moves data in and out: exports to SQL, CSV and JSON,
// imports from CSV and JSON. Jobs run on a session of their own (the
// interface opens one per job), report progress as `transfer-progress`
// events and stop when cancelled.
package transfer

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"sync"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
)

// ProgressEvent is the name of the event Progress is sent as.
const ProgressEvent = "transfer-progress"

// Progress is the payload of the `transfer-progress` event.
type Progress struct {
	// The job the report belongs to (ExportRequest.JobID, ImportRequest.JobID).
	JobID string `json:"jobId"`
	// The table or object being written or read.
	Object string `json:"object"`
	// 1-based position of the object, and how many there are.
	Step  int `json:"step"`
	Steps int `json:"steps"`
	// Rows of the current object so far.
	Rows uint64 `json:"rows"`
}

// reporter turns a job's report function into one that fills in the job id
// and tolerates a nil report.
func reporter(jobID string, report func(Progress)) func(object string, step, steps int, rows uint64) {
	return func(object string, step, steps int, rows uint64) {
		if report != nil {
			report(Progress{JobID: jobID, Object: object, Step: step, Steps: steps, Rows: rows})
		}
	}
}

// Jobs are the running exports and imports: what cancels each one and the
// session it runs on.
type Jobs struct {
	mu   sync.Mutex
	jobs map[string]*job
}

type job struct {
	cancel  context.CancelFunc
	session drivers.Session
}

// Start registers a job running on s. The returned context is cancelled by
// Cancel (or when parent is); pass it to Export or Import. Call Finish when
// the job ends.
func (j *Jobs) Start(parent context.Context, id string, s drivers.Session) context.Context {
	ctx, cancel := context.WithCancel(parent)
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.jobs == nil {
		j.jobs = map[string]*job{}
	}
	if old, ok := j.jobs[id]; ok {
		old.cancel()
	}
	j.jobs[id] = &job{cancel: cancel, session: s}
	return ctx
}

// Finish forgets a job and releases its context.
func (j *Jobs) Finish(id string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if jb, ok := j.jobs[id]; ok {
		jb.cancel()
		delete(j.jobs, id)
	}
}

// Cancel stops a job: its context is cancelled, so the job stops at the next
// batch. It returns the job's session, so the statement running on the
// server can be cancelled too (Session.Cancel); false when no such job runs.
func (j *Jobs) Cancel(id string) (drivers.Session, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	jb, ok := j.jobs[id]
	if !ok {
		return nil, false
	}
	jb.cancel()
	return jb.session, true
}

// ioError reports a file error as the Rust version did: an internal error
// with the system's message (without Go's "open <path>:" prefix).
func ioError(err error) error {
	if err == nil {
		return nil
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return apperr.New(apperr.Internal, pe.Err.Error())
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return apperr.New(apperr.Internal, le.Err.Error())
	}
	return apperr.New(apperr.Internal, err.Error())
}

// cancelledIf returns the cancelled error when ctx is done, else err: a
// statement interrupted by a cancel reports the cancel, not the driver's
// message about it.
func cancelledIf(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil {
		return apperr.CancelledErr()
	}
	return err
}

// rustLines splits text as Rust's str::lines does: at \n, dropping a \r
// before it, with no empty last line for a trailing newline. A \r at the
// very end (no \n after it) stays.
func rustLines(text string) []string {
	if text == "" {
		return nil
	}
	var out []string
	start := 0
	for i := 0; i < len(text); i++ {
		if text[i] == '\n' {
			out = append(out, trimCR(text[start:i]))
			start = i + 1
		}
	}
	if start < len(text) {
		out = append(out, text[start:])
	}
	return out
}

func trimCR(s string) string {
	if n := len(s); n > 0 && s[n-1] == '\r' {
		return s[:n-1]
	}
	return s
}
