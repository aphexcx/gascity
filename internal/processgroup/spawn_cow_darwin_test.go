//go:build darwin && cgo

package processgroup

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestSpawnWaitDelayAfterProcessDone(t *testing.T) {
	alreadyDone := func() error { return os.ErrProcessDone }
	cmd := &exec.Cmd{Cancel: alreadyDone, WaitDelay: time.Millisecond}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	for _, pending := range []bool{true, false} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = w.Close()
			_ = r.Close()
		})
		copies := make(chan error, 1)
		if !pending {
			copies <- nil
		}
		// Wait has reaped the child. Withhold waitDone until the watcher
		// finishes, just as if the waiting goroutine were descheduled.
		waitDone := make(chan struct{})
		timer, got := watchSpawnCancel(ctx, cmd, alreadyDone, waitDone, []*os.File{r}, copies)
		close(waitDone)
		if timer != nil {
			timer.Stop()
			t.Fatal("expired timer handed back to Wait")
		}
		if pending {
			if !errors.Is(got, exec.ErrWaitDelay) {
				t.Errorf("pending pipe: got %v, want ErrWaitDelay", got)
			}
			if _, err := r.Stat(); !errors.Is(err, os.ErrClosed) {
				t.Errorf("pipe left open: %v", err)
			}
		} else if got != nil {
			t.Errorf("finished copy: got %v, want nil", got)
		}
	}
}

func readSelfTaskFaults(tb testing.TB) (cowFaults, totalFaults int64) {
	tb.Helper()
	cow, total, ok := currentTaskFaults()
	if !ok {
		tb.Fatalf("proc_pidinfo(PROC_PIDTASKINFO) failed")
	}
	return cow, total
}

func allocateResidentPages(bytes int) []byte {
	buf := make([]byte, bytes)
	pageSize := os.Getpagesize()
	for i := 0; i < len(buf); i += pageSize {
		buf[i] = byte(i)
	}
	return buf
}

func touchResidentPages(buf []byte, v byte) {
	pageSize := os.Getpagesize()
	for i := 0; i < len(buf); i += pageSize {
		buf[i] ^= v
	}
}

func TestStartDetachedAvoidsCOWFaults(t *testing.T) {
	// Populate 64 MiB of resident pages (4,096 pages on 16 KiB arm64).
	// A fork()-based spawn marks every resident page copy-on-write in the
	// parent's pmap: touching pages while the child has not yet exec'd causes
	// full physical page copies (pti_cow_faults), and touching them after exec
	// still causes minor protection faults (pti_faults, ~4,096 per spawn).
	// A posix_spawn-based spawn marks 0 pages COW and causes ~0 heap faults.
	const spawns = 10
	buf := allocateResidentPages(64 * 1024 * 1024)
	defer runtime.KeepAlive(buf)

	// Warm up one page touch before sampling, then split into disjoint halves so
	// concurrent background writes and main-goroutine touches stay race-free.
	touchResidentPages(buf, 1)
	bgBuf := buf[:len(buf)/2]
	fgBuf := buf[len(buf)/2:]

	var stop atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		var step byte = 1
		for !stop.Load() {
			touchResidentPages(bgBuf, step)
			step++
		}
	}()

	cowBefore, faultsBefore := readSelfTaskFaults(t)
	for i := 0; i < spawns; i++ {
		cmd := exec.Command("/usr/bin/true")
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := StartDetached(cmd, nil); err != nil {
			stop.Store(true)
			<-done
			t.Fatalf("StartDetached(%d): %v", i, err)
		}
		touchResidentPages(fgBuf, byte(i+2))
	}
	stop.Store(true)
	<-done
	cowAfter, faultsAfter := readSelfTaskFaults(t)
	cowDelta := cowAfter - cowBefore
	faultDelta := faultsAfter - faultsBefore
	t.Logf("StartDetached x%d with 64 MiB resident heap: cow_faults=%d total_faults=%d", spawns, cowDelta, faultDelta)

	// fork() triggers tens of thousands of minor/COW faults across the 64 MiB
	// heap (~40,000+ faults); posix_spawn triggers near zero.
	if cowDelta > 2000 || faultDelta > 5000 {
		t.Fatalf("StartDetached incurred cow_faults=%d total_faults=%d over %d spawns (expected cow<2000, faults<5000 via posix_spawn)", cowDelta, faultDelta, spawns)
	}
}

func BenchmarkStartDetachedCOWFaults(b *testing.B) {
	buf := allocateResidentPages(64 * 1024 * 1024)
	defer runtime.KeepAlive(buf)
	touchResidentPages(buf, 1)

	b.ResetTimer()
	cowBefore, faultsBefore := readSelfTaskFaults(b)
	for i := 0; i < b.N; i++ {
		cmd := exec.Command("/usr/bin/true")
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := StartDetached(cmd, nil); err != nil {
			b.Fatalf("StartDetached: %v", err)
		}
		touchResidentPages(buf, byte(i+2))
	}
	cowAfter, faultsAfter := readSelfTaskFaults(b)
	b.StopTimer()

	if b.N > 0 {
		b.ReportMetric(float64(cowAfter-cowBefore)/float64(b.N), "cow_faults/op")
		b.ReportMetric(float64(faultsAfter-faultsBefore)/float64(b.N), "faults/op")
	}
}
