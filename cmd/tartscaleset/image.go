package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	resources "github.com/xtool-org/xtool-runner"
)

const baseImageVersion = "4"

const (
	runnerReleaseCheckInterval = time.Hour
	refreshTimeout             = time.Hour
)

// prepareBaseImage makes sure a base VM of the current image version exists. It
// doesn't wait for a newer GitHub runner; refreshBaseImagePeriodically does that
// in the background.
func prepareBaseImage(ctx context.Context, cfg config, logger *slog.Logger) error {
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	outdated := func() (bool, error) {
		installed, err := readBaseVersions(ctx, cfg)
		return !installed.exists || installed.image != baseImageVersion, err
	}
	needed, err := outdated()
	if err != nil {
		return err
	}
	if !needed {
		logger.Info("Base VM is current", "name", cfg.TartBaseVM, "imageVersion", baseImageVersion)
		return nil
	}
	runnerVersion, err := latestRunnerVersion(ctx, latestRunnerReleaseURL)
	if err != nil {
		return err
	}
	logger.Info("Base VM is missing or outdated", "name", cfg.TartBaseVM, "imageVersion", baseImageVersion)
	return buildBaseImage(ctx, cfg, logger, runnerVersion, outdated)
}

// rebuildBaseImage unconditionally replaces the base VM.
func rebuildBaseImage(ctx context.Context, cfg config, logger *slog.Logger) error {
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	runnerVersion, err := latestRunnerVersion(ctx, latestRunnerReleaseURL)
	if err != nil {
		return err
	}
	return buildBaseImage(ctx, cfg, logger, runnerVersion, func() (bool, error) { return true, nil })
}

// refreshBaseImagePeriodically rebuilds the base VM whenever a new GitHub runner
// is released. GitHub eventually rejects old runners, and the scale set disables
// their self-update.
//
// The build VM occupies a runner slot, obtained from reserveSlot.
func refreshBaseImagePeriodically(ctx context.Context, cfg config, logger *slog.Logger, reserveSlot reserveSlotFunc) {
	ticker := time.NewTicker(runnerReleaseCheckInterval)
	defer ticker.Stop()
	for {
		runnerVersion, err := latestRunnerVersion(ctx, latestRunnerReleaseURL)
		if err == nil {
			err = refreshBaseImage(ctx, cfg, logger, runnerVersion, reserveSlot)
		}
		if err != nil && ctx.Err() == nil {
			logger.Error("Failed to refresh base VM; will retry", "retryIn", runnerReleaseCheckInterval, "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type reserveSlotFunc func(ctx context.Context) (release func(), err error)

func refreshBaseImage(ctx context.Context, cfg config, logger *slog.Logger, runnerVersion string, reserveSlot reserveSlotFunc) error {
	outdated := func() (bool, error) {
		installed, err := readBaseVersions(ctx, cfg)
		return !installed.exists || installed.runner != runnerVersion, err
	}
	needed, err := outdated()
	if err != nil || !needed {
		return err
	}
	logger.Info("Base VM has a different GitHub runner than the latest release; refreshing", "name", cfg.TartBaseVM, "latest", runnerVersion)
	release, err := reserveSlot(ctx)
	if err != nil {
		return fmt.Errorf("reserve a VM slot: %w", err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	return buildBaseImage(ctx, cfg, logger, runnerVersion, outdated)
}

// buildBaseImage provisions a new base VM and swaps it in for the old one, which
// stays usable until then. needed is evaluated once no other build is running, as
// that build may have already done the job.
func buildBaseImage(ctx context.Context, cfg config, logger *slog.Logger, runnerVersion string, needed func() (bool, error)) error {
	buildLock, err := acquireBaseBuildLock(ctx, cfg, func() {
		logger.Info("Waiting for another base VM build to finish", "name", cfg.TartBaseVM)
	})
	if err != nil {
		return err
	}
	defer buildLock.Close()
	if ok, err := needed(); err != nil {
		return err
	} else if !ok {
		logger.Info("Base VM was already rebuilt", "name", cfg.TartBaseVM)
		return nil
	}

	// We hold the build lock, so any existing staging VM was left by a build that
	// was killed before it could clean up.
	stagingPrefix := cfg.TartBaseVM + "-preparing-"
	names, err := tartVMNames(ctx, cfg)
	if err != nil {
		return err
	}
	for _, name := range names {
		if strings.HasPrefix(name, stagingPrefix) {
			logger.Info("Deleting abandoned staging VM", "name", name)
			// Fails if the VM isn't running, which is the usual case.
			_ = runTart(ctx, cfg, "stop", name, "--timeout", "10")
			if err := runTart(ctx, cfg, "delete", name); err != nil {
				return err
			}
		}
	}

	stagingVM := stagingPrefix + strconv.Itoa(os.Getpid())
	var vmCommand *exec.Cmd
	var vmDone <-chan error
	published := false
	defer func() {
		if published {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		if vmCommand != nil {
			_ = runTart(cleanupCtx, cfg, "stop", stagingVM, "--timeout", "10")
			waitForVMProcess(vmCommand, vmDone, 15*time.Second)
		}
		exists, err := tartVMExists(cleanupCtx, cfg, stagingVM)
		if err == nil && exists {
			_ = runTart(cleanupCtx, cfg, "delete", stagingVM)
		}
	}()

	logger.Info("Cloning source image", "source", cfg.TartSourceImage, "name", stagingVM)
	if err := runTart(ctx, cfg, "clone", cfg.TartSourceImage, stagingVM); err != nil {
		return err
	}
	if err := runTart(
		ctx,
		cfg,
		"set",
		stagingVM,
		"--cpu", strconv.Itoa(cfg.TartCPU),
		"--memory", strconv.Itoa(cfg.TartMemoryMB),
		"--disk-size", strconv.Itoa(cfg.TartDiskGB),
	); err != nil {
		return err
	}

	logger.Info("Booting base VM for provisioning", "name", stagingVM)
	vmCommand = newTartCommand(context.Background(), cfg, tartRunArguments(cfg, stagingVM)...)
	vmCommand.Stdout = os.Stdout
	vmCommand.Stderr = os.Stderr
	if err := vmCommand.Start(); err != nil {
		return fmt.Errorf("start Tart base VM: %w", err)
	}
	vmDone = waitForCommand(vmCommand)
	if err := waitForTartGuest(ctx, cfg, stagingVM); err != nil {
		return err
	}

	logger.Info("Installing GitHub runner, Docker, and Docker Compose", "name", stagingVM, "runnerVersion", runnerVersion)
	provisionCommand := newTartCommand(ctx, cfg, "exec", "-i", stagingVM, "/bin/bash", "-s")
	provisionCommand.Stdin = strings.NewReader(
		"RUNNER_VERSION=" + shellQuote(runnerVersion) + "\n" + resources.ProvisionGuestScript,
	)
	provisionCommand.Stdout = os.Stdout
	provisionCommand.Stderr = os.Stderr
	if err := provisionCommand.Run(); err != nil {
		return fmt.Errorf("provision Tart base VM: %w", err)
	}
	if err := runTart(ctx, cfg, "exec", stagingVM, "/bin/sync"); err != nil {
		return err
	}
	if err := runTart(ctx, cfg, "stop", stagingVM, "--timeout", "30"); err != nil {
		return err
	}
	waitForVMProcess(vmCommand, vmDone, 15*time.Second)
	vmCommand = nil
	vmDone = nil

	if err := publishBaseVM(ctx, cfg, stagingVM, runnerVersion); err != nil {
		return err
	}
	published = true
	logger.Info("Base VM is ready", "name", cfg.TartBaseVM, "imageVersion", baseImageVersion, "runnerVersion", runnerVersion)
	return nil
}

func publishBaseVM(ctx context.Context, cfg config, stagingVM, runnerVersion string) error {
	lock, err := acquireBaseVMLock(ctx, cfg)
	if err != nil {
		return err
	}
	defer lock.Close()
	// Being interrupted between the delete and the rename would leave no base VM.
	ctx = context.WithoutCancel(ctx)
	exists, err := tartVMExists(ctx, cfg, cfg.TartBaseVM)
	if err != nil {
		return err
	}
	if exists {
		if err := runTart(ctx, cfg, "delete", cfg.TartBaseVM); err != nil {
			return err
		}
	}
	if err := runTart(ctx, cfg, "rename", stagingVM, cfg.TartBaseVM); err != nil {
		return err
	}
	if err := os.WriteFile(imageVersionFile(cfg), []byte(baseImageVersion+"\n"), 0o600); err != nil {
		return fmt.Errorf("record base image version: %w", err)
	}
	if err := os.WriteFile(runnerVersionFile(cfg), []byte(runnerVersion+"\n"), 0o600); err != nil {
		return fmt.Errorf("record base runner version: %w", err)
	}
	return nil
}

// cloneBaseVM creates a runner VM. It applies the configured CPU and memory, as the
// base VM may have been built with different settings.
func cloneBaseVM(ctx context.Context, cfg config, name string) error {
	lock, err := acquireBaseVMLock(ctx, cfg)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := runTart(ctx, cfg, "clone", cfg.TartBaseVM, name); err != nil {
		return err
	}
	return runTart(
		ctx,
		cfg,
		"set",
		name,
		"--random-mac",
		"--cpu", strconv.Itoa(cfg.TartCPU),
		"--memory", strconv.Itoa(cfg.TartMemoryMB),
	)
}

type baseVersions struct {
	exists bool
	image  string
	runner string // empty if the base VM predates runner version tracking
}

func readBaseVersions(ctx context.Context, cfg config) (versions baseVersions, err error) {
	lock, err := acquireBaseVMLock(ctx, cfg)
	if err != nil {
		return versions, err
	}
	defer lock.Close()
	if versions.exists, err = tartVMExists(ctx, cfg, cfg.TartBaseVM); err != nil {
		return versions, err
	}
	if versions.image, err = readVersion(imageVersionFile(cfg)); err != nil {
		return versions, err
	}
	versions.runner, err = readVersion(runnerVersionFile(cfg))
	return versions, err
}

func imageVersionFile(cfg config) string {
	return filepath.Join(cfg.StateDir, cfg.TartBaseVM+".image-version")
}

func runnerVersionFile(cfg config) string {
	return filepath.Join(cfg.StateDir, cfg.TartBaseVM+".runner-version")
}

func readVersion(path string) (string, error) {
	contents, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read base VM version: %w", err)
	}
	return strings.TrimSpace(string(contents)), nil
}

func waitForVMProcess(command *exec.Cmd, done <-chan error, timeout time.Duration) {
	if command == nil || done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(timeout):
		if command.Process != nil {
			_ = command.Process.Kill()
		}
		<-done
	}
}
