package workflow

import (
	"strings"

	"github.com/f1bonacc1/ebind/task"
)

// The ID of a step's task is also its Nats-Msg-Id: a step can be dispatched
// more than once (two schedulers race, an event is handled again), and
// JetStream drops the copies because they carry the same ID. Two rules follow:
//
//   - Every dispatch of one step must use the same ID, whoever makes it.
//   - Two DAGs must never share an ID within the dedupe window, or the second
//     one's task is dropped and its step stays running forever. A generated
//     DAG ID is unique; a pinned one (WithDAGID) can be deleted and submitted
//     again, so its steps also carry an ID unique to the Submit call.
//
// StepRecord.TaskID is where the dispatchers agree. It is written when the
// record is created and never changed, and a scheduler older than the field
// drops it when it marks the step running, because it rewrites the record
// without it. So the stored record of a running step names the ID its task
// was sent with in that case too, and a dispatch must take the ID from the
// record as stored after the step became running, never from an earlier read
// and never derive it from the meta.

// stepTaskID returns the task ID of a step. run is unique to one Submit call
// of a DAG with a pinned ID, and empty otherwise.
//
// Every form has a ':', which client.EnqueueOptions.ID refuses, so a caller's
// task can't suppress a step.
func stepTaskID(dagID, stepID, run string) string {
	id := dagID + ":" + stepID
	if run != "" {
		id += ":" + run
	}
	return id
}

// taskID returns the ID to dispatch the step with.
func (s StepRecord) taskID() string {
	if s.TaskID != "" {
		return s.TaskID
	}
	return stepTaskID(s.DAGID, s.StepID, "")
}

// ownsTask reports whether t is a task of this step, and not one left behind
// by a deleted DAG with the same ID. A record without a TaskID can't tell, so
// it accepts every task.
func (s StepRecord) ownsTask(t *task.Task) bool {
	return s.TaskID == "" || s.TaskID == t.ID
}

// taskRun returns the run part of a step's task ID, empty if it has none.
func taskRun(t *task.Task) string {
	run, ok := strings.CutPrefix(t.ID, stepTaskID(t.DAGID, t.StepID, "")+":")
	if !ok {
		return ""
	}
	return run
}
