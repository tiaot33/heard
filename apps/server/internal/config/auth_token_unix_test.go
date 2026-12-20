//go:build !windows

package config

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestUnixAuthTokenFIFORejectedWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "auth_token")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("syscall.Mkfifo: %v", err)
	}

	start := time.Now()
	if _, err := readVerifiedTokenFile(fifoPath); err == nil {
		t.Fatal("expected readVerifiedTokenFile to reject FIFO")
	}
	if elapsed := time.Since(start); elapsed >= 200*time.Millisecond {
		t.Fatalf("readVerifiedTokenFile took %v on FIFO, want < 200ms", elapsed)
	}

	start = time.Now()
	if _, _, _, err := EnsureLoopbackAuthToken(dir); err == nil {
		t.Fatal("expected EnsureLoopbackAuthToken to reject FIFO")
	}
	if elapsed := time.Since(start); elapsed >= 200*time.Millisecond {
		t.Fatalf("EnsureLoopbackAuthToken took %v on FIFO, want < 200ms", elapsed)
	}

	primaryDir := t.TempDir()
	start = time.Now()
	if _, _, err := MirrorLoopbackAuthToken("0123456789abcdef", primaryDir, dir); err == nil {
		t.Fatal("expected MirrorLoopbackAuthToken to reject FIFO")
	}
	if elapsed := time.Since(start); elapsed >= 200*time.Millisecond {
		t.Fatalf("MirrorLoopbackAuthToken took %v on FIFO, want < 200ms", elapsed)
	}
}
