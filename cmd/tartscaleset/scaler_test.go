package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

func TestConfigureVMOutput(t *testing.T) {
	stateDir := t.TempDir()
	scaler := &tartScaler{cfg: config{StateDir: stateDir}}
	runner := &runnerVM{name: "xtool-runner-test", vmCommand: &exec.Cmd{}}
	if err := scaler.configureVMOutput(runner); err != nil {
		t.Fatal(err)
	}
	if runner.vmLog != nil || runner.vmCommand.Stdout != nil || runner.vmCommand.Stderr != nil {
		t.Fatal("VM output should be discarded by default")
	}
	if _, err := os.Stat(filepath.Join(stateDir, "logs")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("default VM output created a logs directory: %v", err)
	}

	scaler.cfg.TartVMLogs = true
	runner = &runnerVM{name: "xtool-runner-test", vmCommand: &exec.Cmd{}}
	if err := scaler.configureVMOutput(runner); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.vmLog.Close() })
	if runner.vmCommand.Stdout != runner.vmLog || runner.vmCommand.Stderr != runner.vmLog {
		t.Fatal("enabled VM output should use the per-VM log file")
	}
	if _, err := os.Stat(filepath.Join(stateDir, "logs", runner.name+".vm.log")); err != nil {
		t.Fatalf("enabled VM output did not create a log file: %v", err)
	}
}

func TestRunnerAlive(t *testing.T) {
	for _, test := range []struct {
		name      string
		exitCode  string
		response  string
		wantAlive bool
		wantErr   bool
	}{
		{name: "listener present", exitCode: "0", response: "alive", wantAlive: true},
		{name: "listener absent", exitCode: "0", response: "absent"},
		{name: "probe failure", exitCode: "2", wantErr: true},
		{name: "unexpected response", exitCode: "0", response: "other", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			tart := filepath.Join(t.TempDir(), "tart")
			script := "#!/bin/sh\n[ \"$1\" = exec ] && [ \"$3\" = /bin/sh ] && [ \"$4\" = -c ] || exit 2\necho " + test.response + "\nexit " + test.exitCode + "\n"
			if err := os.WriteFile(tart, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			alive, err := runnerAlive(context.Background(), config{TartBin: tart}, "runner-vm")
			if alive != test.wantAlive || (err != nil) != test.wantErr {
				t.Fatalf("runnerAlive() = (%t, %v), want alive=%t error=%t", alive, err, test.wantAlive, test.wantErr)
			}
		})
	}
}

func TestRunnerHealth(t *testing.T) {
	var health runnerHealth
	for range 2 {
		if health.observe(false, nil) {
			t.Fatal("runner declared unhealthy before three confirmed absences")
		}
	}
	if !health.observe(false, nil) {
		t.Fatal("runner not declared unhealthy after three confirmed absences")
	}
	if health.observe(true, nil) || health.absences != 0 {
		t.Fatal("healthy probe did not reset absence count")
	}
	for range 11 {
		if health.observe(false, errors.New("temporary RPC failure")) {
			t.Fatal("runner declared unhealthy before twelve probe errors")
		}
	}
	if !health.observe(false, errors.New("temporary RPC failure")) {
		t.Fatal("runner not declared unhealthy after twelve probe errors")
	}
}

// newSlotTestScaler returns a scaler with room for two runners, whose GitHub
// registrations can be removed unless listed in running.
func newSlotTestScaler(t *testing.T, running map[int64]bool, runners ...*runnerVM) *tartScaler {
	t.Helper()
	host := newFakeTartHost(t)
	host.cfg.MaxRunners = 2
	scaler := &tartScaler{
		ctx:     t.Context(),
		cfg:     host.cfg,
		runners: newRunnerState(),
		logger:  slog.New(slog.DiscardHandler),
		deregister: func(_ context.Context, id int64) error {
			if running[id] {
				return scaleset.JobStillRunningError
			}
			return nil
		},
	}
	for _, runner := range runners {
		scaler.runners.add(runner)
	}
	return scaler
}

func TestReserveSlotUsesSpareCapacity(t *testing.T) {
	scaler := newSlotTestScaler(t, nil, &runnerVM{name: "a", id: 1})
	release, err := scaler.reserveSlot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !scaler.runners.has("a") {
		t.Fatal("idle runner was removed despite a spare slot")
	}
	// Starting another runner would fail, as there is no base VM to clone.
	if count, err := scaler.HandleDesiredRunnerCount(t.Context(), 2); count != 1 || err != nil {
		t.Fatalf("scaled into the reserved slot: count=%d, err=%v", count, err)
	}
	scaler.desiredCount = 0
	release()
	if scaler.runnerLimitLocked() != 2 {
		t.Fatal("slot was not released")
	}
}

func TestReserveSlotRemovesOnlyIdleRunners(t *testing.T) {
	// GitHub has started a job on b, but we haven't been told yet.
	scaler := newSlotTestScaler(t, map[int64]bool{2: true}, &runnerVM{name: "a", id: 1}, &runnerVM{name: "b", id: 2})
	if _, err := scaler.reserveSlot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if scaler.runners.has("a") || !scaler.runners.has("b") {
		t.Fatal("reserving a slot should remove the idle runner and keep the running one")
	}
}

func TestReserveSlotWaitsForBusyRunners(t *testing.T) {
	scaler := newSlotTestScaler(t, nil, &runnerVM{name: "a", id: 1, busy: true}, &runnerVM{name: "b", id: 2, busy: true})
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := scaler.reserveSlot(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("reserveSlot() = %v, want deadline exceeded", err)
	}
	if scaler.runners.count() != 2 || scaler.slotReserved {
		t.Fatal("giving up on a slot should keep busy runners and release the reservation")
	}

	scaler.slotReserved = true
	scaler.desiredCount = 2
	if err := scaler.replaceRunner("a"); err != nil {
		t.Fatalf("finished runner was replaced while its slot was reserved: %v", err)
	}
	if !scaler.vacateSlot(t.Context()) {
		t.Fatal("slot is not free after a runner finished")
	}
}
