//go:build windows

package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"golang.org/x/sys/windows/svc"
)

// driveService runs Execute with the given run stub and returns the
// emitted statuses plus the exit code. stopAfter sends svc.Stop once the
// service reports Running.
func driveService(t *testing.T, run func(context.Context) error, stop bool) ([]svc.State, uint32) {
	t.Helper()
	s := &syncdService{run: run}
	reqs := make(chan svc.ChangeRequest)
	changes := make(chan svc.Status, 16)
	type result struct {
		ssec  bool
		errno uint32
	}
	done := make(chan result, 1)
	go func() {
		ssec, errno := s.Execute(nil, reqs, changes)
		done <- result{ssec, errno}
	}()

	var states []svc.State
	collect := func() {
		for {
			select {
			case st := <-changes:
				states = append(states, st.State)
			default:
				return
			}
		}
	}

	deadline := time.After(15 * time.Second)
	for {
		collect()
		select {
		case r := <-done:
			collect()
			close(reqs)
			return states, r.errno
		case <-deadline:
			t.Fatal("Execute did not return in time")
		default:
		}
		if stop && len(states) > 0 && states[len(states)-1] == svc.Running {
			reqs <- svc.ChangeRequest{Cmd: svc.Stop}
			stop = false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestService_GracefulStop: SCM Stop cancels the loop ctx, the handler
// waits for the run to finish and exits 0 (no SCM failure restart).
func TestService_GracefulStop(t *testing.T) {
	var cancelled bool
	run := func(ctx context.Context) error {
		<-ctx.Done()
		cancelled = true
		return nil
	}
	states, errno := driveService(t, run, true)
	if errno != 0 {
		t.Fatalf("exit code = %d, want 0", errno)
	}
	if !cancelled {
		t.Fatal("run ctx was not cancelled on Stop")
	}
	want := []svc.State{svc.StartPending, svc.Running, svc.StopPending}
	if len(states) != len(want) {
		t.Fatalf("states = %v, want %v", states, want)
	}
	for i := range want {
		if states[i] != want[i] {
			t.Fatalf("states = %v, want %v", states, want)
		}
	}
}

// TestService_StartupError: a fatal startup error exits non-zero so SCM
// failure recovery (restart) applies.
func TestService_StartupError(t *testing.T) {
	run := func(ctx context.Context) error { return errors.New("lock held") }
	_, errno := driveService(t, run, false)
	if errno == 0 {
		t.Fatal("exit code 0 on startup error, want non-zero")
	}
}

// TestService_Interrogate: the handler echoes CurrentStatus.
func TestService_Interrogate(t *testing.T) {
	s := &syncdService{run: func(ctx context.Context) error { <-ctx.Done(); return nil }}
	reqs := make(chan svc.ChangeRequest)
	changes := make(chan svc.Status, 16)
	done := make(chan uint32, 1)
	go func() {
		_, errno := s.Execute(nil, reqs, changes)
		done <- errno
	}()
	wait := func(want svc.State) {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for {
			select {
			case st := <-changes:
				if st.State == want {
					return
				}
			case <-deadline:
				t.Fatalf("timeout waiting for state %v", want)
			}
		}
	}
	wait(svc.StartPending)
	wait(svc.Running)
	reqs <- svc.ChangeRequest{Cmd: svc.Interrogate, CurrentStatus: svc.Status{State: svc.Running}}
	wait(svc.Running)
	reqs <- svc.ChangeRequest{Cmd: svc.Stop}
	select {
	case errno := <-done:
		if errno != 0 {
			t.Fatalf("exit code = %d, want 0", errno)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Execute did not return after Stop")
	}
	close(reqs)
}
