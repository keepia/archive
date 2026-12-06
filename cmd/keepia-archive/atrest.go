package main

import (
	"context"
	"errors"
	"time"

	"github.com/keepia/archive/internal/archive"
	"github.com/keepia/archive/internal/blobstore"
)

// writerStopped is the cause of the root context when a writer must stop
// (#392, part 2): its writers lock is gone, or encryption at rest changed
// under it. main exits non-zero with it, so that Compose restarts the
// process under the start-up rules.
type writerStopped struct{ err error }

func (e *writerStopped) Error() string { return e.err.Error() }
func (e *writerStopped) Unwrap() error { return e.err }

// stopProcess cancels the root context with a cause (set by main).
var stopProcess context.CancelCauseFunc = func(error) {}

// writersTick, for tests, drives the writers lock's check instead of its
// ticker.
var writersTick <-chan time.Time

// openArchiveBlobs opens the blob store for a command that writes or reads
// message files, after the start-up checks of encryption at rest
// (archive.OpenAtRest), and opens the content keys (#22): every such
// command reads or writes mail content. The caller closes the result when
// it is done, which releases a writer's lock.
func openArchiveBlobs(ctx context.Context, a *app, command string, role archive.AtRestRole) (*blobstore.Store, *archive.AtRest, error) {
	return openAtRest(ctx, a, command, role, true)
}

// openArchiveFiles is openArchiveBlobs without the content keys, for
// `backup`, which reads no content: a dump holds the content keys wrapped,
// and a backup is never refused for a content key.
func openArchiveFiles(ctx context.Context, a *app, command string, role archive.AtRestRole) (*blobstore.Store, *archive.AtRest, error) {
	return openAtRest(ctx, a, command, role, false)
}

func openAtRest(ctx context.Context, a *app, command string, role archive.AtRestRole, contentKeys bool) (*blobstore.Store, *archive.AtRest, error) {
	blobs, err := openBlobs(a.cfg.DataDir)
	if err != nil {
		return nil, nil, err
	}
	ar, err := archive.OpenAtRest(ctx, a.store, blobs, a.atRestOptions(command, role, contentKeys))
	if err != nil {
		return nil, nil, contentKeyRefusal(err)
	}
	return blobs, ar, nil
}

func (a *app) atRestOptions(command string, role archive.AtRestRole, contentKeys bool) archive.AtRestOptions {
	return archive.AtRestOptions{
		DataDir: a.cfg.DataDir, KEK: a.cfg.ArchiveKey, Role: role, Command: command,
		OnLost: func(err error) { stopProcess(&writerStopped{err: err}) },
		Tick:   writersTick, Logger: newLogger(a.cfg.LogLevel), ContentKeys: contentKeys,
	}
}

// openContentKeys opens the keyring and the content keys (#22) for a
// command that reads mail content or matches legal holds from the
// database but reads no message file (`hold add`, `retention preview`,
// `show` and `confirm`, `account purge`, `fill NAME`). It runs before the
// command changes anything. It takes the reader role: no writers lock, so
// it runs beside serve and the worker; it needs the archive key while
// encryption at rest is on, as export does. The caller closes the result.
func openContentKeys(ctx context.Context, a *app, command string) (*archive.AtRest, error) {
	ar, err := archive.OpenAtRest(ctx, a.store, nil, a.atRestOptions(command, archive.RoleReader, true))
	if err != nil {
		return nil, contentKeyRefusal(err)
	}
	return ar, nil
}

// contentKeyRefusal gives a content key that does not unwrap the exit code
// of a refused start (4).
func contentKeyRefusal(err error) error {
	var ck *archive.ContentKeyError
	if errors.As(err, &ck) {
		return &codedError{code: exitStartRefused, msg: err.Error(), err: err}
	}
	return err
}
