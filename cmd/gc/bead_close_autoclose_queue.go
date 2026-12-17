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

// beadCloseAutocloseQueueCap bounds the passes waiting for a worker. A close
// that finds the queue full is reported on stderr and its pass is skipped.
const beadCloseAutocloseQueueCap = 1024

// beadCloseAutocloseQueue runs every autoclose pass the controller dispatches.
var beadCloseAutocloseQueue = newBoundedTaskQueue(beadCloseAutocloseWorkers, beadCloseAutocloseQueueCap, os.Stderr)

// boundedTaskQueue runs submitted tasks in FIFO order on at most a fixed
// number of goroutines. Workers start when a task arrives and exit as soon as
// the queue is empty, so an idle queue holds no goroutines and needs no
// shutdown.
type boundedTaskQueue struct {
	mu       sync.Mutex
	pending  []boundedTask
	running  int
	workers  int
	capacity int
	stderr   io.Writer
}

type boundedTask struct {
	label string
	fn    func()
}

func newBoundedTaskQueue(workers, capacity int, stderr io.Writer) *boundedTaskQueue {
	return &boundedTaskQueue{
		workers:  max(workers, 1),
		capacity: max(capacity, 1),
		stderr:   stderr,
	}
}

// Submit queues fn and reports whether it was accepted. A full queue refuses
// the task and says so on stderr, naming label.
func (q *boundedTaskQueue) Submit(label string, fn func()) bool {
	q.mu.Lock()
	if len(q.pending) >= q.capacity {
		q.mu.Unlock()
		fmt.Fprintf(q.stderr, "autoclose: queue full (%d waiting); skipped the pass for %s\n", q.capacity, label) //nolint:errcheck // best-effort stderr
		return false
	}
	q.pending = append(q.pending, boundedTask{label: label, fn: fn})
	startWorker := q.running < q.workers
	if startWorker {
		q.running++
	}
	q.mu.Unlock()
	if startWorker {
		go q.work()
	}
	return true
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
		q.mu.Unlock()
		task.fn()
	}
}
