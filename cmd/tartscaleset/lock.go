package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

var errLocked = errors.New("already locked")

type processLock struct {
	file *os.File
}

func acquireControllerLock(cfg config) (*processLock, error) {
	controllersDir := filepath.Join(cfg.StateDir, "controllers")
	if err := os.MkdirAll(controllersDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state directory: %w", err)
	}
	lock, err := tryLock(filepath.Join(controllersDir, "controller-"+stateKey(cfg.ScaleSetName)+".lock"))
	if errors.Is(err, errLocked) {
		return nil, fmt.Errorf("another controller is already running for scale set %s", cfg.ScaleSetName)
	}
	return lock, err
}

// acquireBaseBuildLock serializes base VM builds across the controller and
// `tartscaleset rebuild`. It is held for the whole build.
func acquireBaseBuildLock(ctx context.Context, cfg config, onWait func()) (*processLock, error) {
	return waitForLock(ctx, filepath.Join(cfg.StateDir, cfg.TartBaseVM+".build.lock"), onWait)
}

// acquireBaseVMLock guards the base VM and its version files. It is only held
// briefly, so that runners can keep starting while a replacement is built.
func acquireBaseVMLock(ctx context.Context, cfg config) (*processLock, error) {
	return waitForLock(ctx, filepath.Join(cfg.StateDir, cfg.TartBaseVM+".lock"), func() {})
}

func waitForLock(ctx context.Context, path string, onWait func()) (*processLock, error) {
	lock, err := tryLock(path)
	if !errors.Is(err, errLocked) {
		return lock, err
	}
	onWait()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
		if lock, err := tryLock(path); !errors.Is(err, errLocked) {
			return lock, err
		}
	}
}

func tryLock(path string) (*processLock, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock: %w", err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errLocked
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return &processLock{file: file}, nil
}

func (l *processLock) Close() error {
	unlockErr := syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	closeErr := l.file.Close()
	return errors.Join(unlockErr, closeErr)
}

func stateKey(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:8])
}
