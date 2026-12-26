package main

import (
	"fmt"
	"io"
	"os"
	"sync"
)

// beadCloseAutocloseWorkers caps how many bead.closed autoclose passes run at
// once in this process. A pass makes several store reads in sequence, and on a
// bd-backed store every read is a bd process, so the cap is what keeps a burst
// of closes from becoming a burst of bd processes.
const beadCloseAutocloseWorkers = 2

// beadCloseAutocloseBacklogReport is the first backlog size the queue reports
// on stderr. It reports again each time the backlog doubles past that.
const beadCloseAutocloseBacklogReport = 1024

// beadCloseAutocloseQueue runs every autoclose pass the controller dispatches.
var beadCloseAutocloseQueue = newBoundedTaskQueue(beadCloseAutocloseWorkers, beadCloseAutocloseBacklogReport, os.Stderr)

// boundedTaskQueue runs submitted tasks in FIFO order on at most a fixed
// number of goroutines. It bounds concurrency, never the backlog: every
// submitted task runs. An autoclose pass is the only dispatch of its bead.closed
// event, and the sweep that backs it up skips stepless workflow roots, so a
// dropped pass could leave a root open for good. Workers start when a task
// arrives and exit as soon as the queue is empty, so an idle queue holds no
// goroutines and needs no shutdown.
type boundedTaskQueue struct {
	mu      sync.Mutex
	pending []boundedTask
	running int
	workers int
	// reportAt is the first backlog size reported on stderr; nextReport is
	// the next one, doubled after each report and reset once the backlog
	// drains.
	reportAt   int
	nextReport int
	stderr     io.Writer
}

type boundedTask struct {
	label string
	fn    func()
}

func newBoundedTaskQueue(workers, reportAt int, stderr io.Writer) *boundedTaskQueue {
	reportAt = max(reportAt, 1)
	return &boundedTaskQueue{
		workers:    max(workers, 1),
		reportAt:   reportAt,
		nextReport: reportAt,
		stderr:     stderr,
	}
}

// Submit queues fn behind every task already waiting. It never refuses a
// task. A backlog that reaches the report size, and each doubling past it, is
// reported on stderr, naming label.
func (q *boundedTaskQueue) Submit(label string, fn func()) {
	q.mu.Lock()
	q.pending = append(q.pending, boundedTask{label: label, fn: fn})
	waiting := len(q.pending)
	report := waiting >= q.nextReport
	if report {
		q.nextReport = waiting * 2
	}
	stderr := q.stderr
	startWorker := q.running < q.workers
	if startWorker {
		q.running++
	}
	q.mu.Unlock()
	if report {
		fmt.Fprintf(stderr, "autoclose: %d passes waiting for %d workers (latest: %s); none are dropped\n", waiting, q.workers, label) //nolint:errcheck // best-effort stderr
	}
	if startWorker {
		go q.work()
	}
}

func (q *boundedTaskQueue) work() {
	for {
		q.mu.Lock()
		if len(q.pending) == 0 {
			q.running--
			q.mu.Unlock()
			return
		}
		task := q.pending[0]
		q.pending[0] = boundedTask{}
		q.pending = q.pending[1:]
		if len(q.pending) == 0 {
			q.nextReport = q.reportAt
		}
		q.mu.Unlock()
		task.fn()
	}
}
