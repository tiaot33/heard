//go:build !unix

package pullsync

import (
	"context"
	"path/filepath"
	"sync"
)

var (
	inProcLockMu    sync.Mutex
	inProcPathLocks = map[string]chan struct{}{}
)

func acquireTokenFileLock(ctx context.Context, lockPath string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := filepath.Clean(lockPath)
	inProcLockMu.Lock()
	ch, ok := inProcPathLocks[key]
	if !ok {
		ch = make(chan struct{}, 1)
		inProcPathLocks[key] = ch
	}
	inProcLockMu.Unlock()

	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
