package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeTart keeps each VM as a file in a directory. The file holds the script that
// provisioned the VM, so tests can tell which build a VM came from.
const fakeTart = `#!/bin/sh
cd "$FAKE_TART_VMS" || exit 1
echo "$*" >> ../calls
case "$1" in
  list) ls ;;
  clone) if [ "$2" = source ]; then : > "$3"; else cp "$2" "$3"; fi ;;
  set) ;;
  run) while [ ! -e "../stopped" ]; do sleep 0.02; done; rm ../stopped ;;
  stop) case "$2" in *-abandoned) exit 1 ;; esac; : > ../stopped ;;
  exec)
    if [ "$2" = -i ]; then
      [ -z "$FAKE_TART_FAIL_PROVISION" ] || exit 1
      cat > "$3"
    fi ;;
  delete) rm "$2" ;;
  rename) mv "$2" "$3" ;;
  *) exit 1 ;;
esac
`

type fakeTartHost struct {
	cfg config
	dir string
}

func newFakeTartHost(t *testing.T) fakeTartHost {
	t.Helper()
	dir := t.TempDir()
	host := fakeTartHost{dir: dir, cfg: config{
		StateDir:          filepath.Join(dir, "state"),
		TartBin:           filepath.Join(dir, "tart"),
		TartBaseVM:        "base",
		TartSourceImage:   "source",
		VMReadyTimeoutSec: 10,
	}}
	for _, path := range []string{host.cfg.StateDir, filepath.Join(dir, "vms")} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("FAKE_TART_VMS", filepath.Join(dir, "vms"))
	host.write(t, "tart", fakeTart)
	if err := os.Chmod(host.cfg.TartBin, 0o700); err != nil {
		t.Fatal(err)
	}
	return host
}

func (h fakeTartHost) write(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, path), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (h fakeTartHost) read(t *testing.T, path string) string {
	t.Helper()
	contents, err := os.ReadFile(filepath.Join(h.dir, path))
	if err != nil {
		t.Fatal(err)
	}
	return string(contents)
}

func (h fakeTartHost) requireVMs(t *testing.T, want ...string) {
	t.Helper()
	names, err := tartVMNames(t.Context(), h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(names, want) {
		t.Fatalf("VMs = %v, want %v", names, want)
	}
}

func freeSlot(context.Context) (func(), error) {
	return func() {}, nil
}

func TestRefreshBaseImageRebuildsForNewRunner(t *testing.T) {
	host := newFakeTartHost(t)
	host.write(t, "vms/base", "old")
	host.write(t, "vms/base-preparing-abandoned", "")
	host.write(t, "vms/unrelated", "")
	host.write(t, "state/base.image-version", baseImageVersion+"\n")
	host.write(t, "state/base.runner-version", "1.0.0\n")

	if err := refreshBaseImage(t.Context(), host.cfg, slog.New(slog.DiscardHandler), "1.1.0", freeSlot); err != nil {
		t.Fatal(err)
	}
	host.requireVMs(t, "base", "unrelated")
	if script := host.read(t, "vms/base"); !strings.HasPrefix(script, "RUNNER_VERSION='1.1.0'\n#!/bin/bash\n") {
		t.Fatalf("base VM was not provisioned with the new runner: %.60q", script)
	}
	versions, err := readBaseVersions(t.Context(), host.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if want := (baseVersions{exists: true, image: baseImageVersion, runner: "1.1.0"}); versions != want {
		t.Fatalf("versions = %+v, want %+v", versions, want)
	}
}

func TestRefreshBaseImageSkipsCurrentRunner(t *testing.T) {
	host := newFakeTartHost(t)
	host.write(t, "vms/base", "old")
	host.write(t, "state/base.runner-version", "1.1.0\n")

	if err := refreshBaseImage(t.Context(), host.cfg, slog.New(slog.DiscardHandler), "1.1.0", freeSlot); err != nil {
		t.Fatal(err)
	}
	if got := host.read(t, "vms/base"); got != "old" {
		t.Fatalf("current base VM was rebuilt: %.60q", got)
	}
}

func TestFailedRefreshKeepsBaseVM(t *testing.T) {
	host := newFakeTartHost(t)
	host.write(t, "vms/base", "old")
	host.write(t, "state/base.runner-version", "1.0.0\n")
	t.Setenv("FAKE_TART_FAIL_PROVISION", "1")

	if err := refreshBaseImage(t.Context(), host.cfg, slog.New(slog.DiscardHandler), "1.1.0", freeSlot); err == nil {
		t.Fatal("failed provisioning was not reported")
	}
	host.requireVMs(t, "base")
	if got := host.read(t, "vms/base"); got != "old" {
		t.Fatalf("failed refresh changed the base VM: %.60q", got)
	}
	if got := host.read(t, "state/base.runner-version"); got != "1.0.0\n" {
		t.Fatalf("failed refresh recorded runner version %q", got)
	}
}

func TestBuildBaseImageRechecksAfterWaiting(t *testing.T) {
	host := newFakeTartHost(t)
	host.write(t, "vms/base", "old")
	host.write(t, "state/base.runner-version", "1.0.0\n")
	lock, err := acquireBaseBuildLock(t.Context(), host.cfg, func() {})
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		done <- refreshBaseImage(t.Context(), host.cfg, slog.New(slog.DiscardHandler), "1.1.0", freeSlot)
	}()
	select {
	case err := <-done:
		t.Fatalf("refresh did not wait for the running build: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	// Runners must still be able to start during a build.
	if err := cloneBaseVM(t.Context(), host.cfg, "runner"); err != nil {
		t.Fatal(err)
	}
	host.write(t, "state/base.runner-version", "1.1.0\n")
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := host.read(t, "vms/base"); got != "old" {
		t.Fatalf("base VM was rebuilt twice: %.60q", got)
	}
}

func TestCloneBaseVMAppliesResources(t *testing.T) {
	host := newFakeTartHost(t)
	host.write(t, "vms/base", "old")
	host.cfg.TartCPU, host.cfg.TartMemoryMB = 3, 6144

	if err := cloneBaseVM(t.Context(), host.cfg, "runner"); err != nil {
		t.Fatal(err)
	}
	want := "clone base runner\nset runner --random-mac --cpu 3 --memory 6144\n"
	if got := host.read(t, "calls"); got != want {
		t.Fatalf("tart calls = %q, want %q", got, want)
	}
}

func TestCloneBaseVMWaitsForSwap(t *testing.T) {
	host := newFakeTartHost(t)
	host.write(t, "vms/base", "old")
	lock, err := acquireBaseVMLock(t.Context(), host.cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if err := cloneBaseVM(ctx, host.cfg, "runner"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cloneBaseVM() = %v, want deadline exceeded", err)
	}
	host.requireVMs(t, "base")
}

func TestLatestRunnerVersion(t *testing.T) {
	for _, test := range []struct {
		name, body, want string
		status           int
	}{
		{name: "release", status: http.StatusOK, body: `{"tag_name":"v2.339.1"}`, want: "2.339.1"},
		{name: "no tag", status: http.StatusOK, body: `{}`},
		{name: "rate limited", status: http.StatusForbidden, body: `{"message":"rate limit"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()
			got, err := latestRunnerVersion(t.Context(), server.URL)
			if got != test.want || (err != nil) != (test.want == "") {
				t.Fatalf("latestRunnerVersion() = (%q, %v), want %q", got, err, test.want)
			}
		})
	}
}
