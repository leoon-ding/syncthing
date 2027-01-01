// Copyright (C) 2027 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package model

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/syncthing/syncthing/lib/config"
	"github.com/syncthing/syncthing/lib/fs"
	"github.com/syncthing/syncthing/lib/osutil"
	"github.com/syncthing/syncthing/lib/protocol"
)

// ReceiveFolderBinder selects a run-local policy for each receive-only
// runner. Return (nil, nil) only for unmanaged folders. An error blocks the
// runner until reconfiguration, including any legacy versioner. Binding is
// outside the model lock and may precede the previous runner's shutdown.
// Do not start work here. Verify the binding again at each handoff.
type ReceiveFolderBinder func(folderID, root string) (ReceivePolicy, error)

// ReceivePolicy owns durable intents and their recovery. Calls may overlap
// between the puller, finisher and index writer. Do not reenter the runner,
// wait for publishing or retain borrowed slices from file descriptions.
type ReceivePolicy interface {
	// Check is a memory-only admission check for name and overlapping paths.
	// The owner must reject writes conflicting with unacknowledged moves
	// (including both legs of a rename) until recovery, also after restart.
	Check(name string) error
	// Prepare must persist ownership of a fresh, private destination before
	// returning. Only regular files needing protection reach this method.
	Prepare(ReceiveChange) (ReceiveHandoff, error)
	// Committed reports successful pull and Revert index updates before
	// the next pull. Tombstones for ReceiveRevert handoffs carry the
	// original local sequence, before the index assigns a new one.
	// This is a wakeup, never the sole recovery record.
	Committed([]protocol.FileInfo)
}

type ReceiveAction uint8

const (
	ReceiveDelete  ReceiveAction = iota + 1
	ReceiveReplace               // file to directory or symlink
	ReceiveRename                // source deletion of a rename shortcut
	ReceiveRevert                // locally added item discarded by Revert
)

// ReceiveChange describes a pending change to the current item.
// Target is the desired revision at Current.Name (empty for a local
// revert). RenameTo identifies the other leg of a rename shortcut.
type ReceiveChange struct {
	Action          ReceiveAction
	Current, Target protocol.FileInfo
	RenameTo        protocol.FileInfo
	SiblingBefore   protocol.FileInfo // prior sibling version, only a hint for non-batched deletion
}

// ReceiveHandoff binds both callbacks to one durable operation, never to
// the latest occupant of a path. Destination is absolute, outside the sync
// root, in an application-owned, link-free private directory on the same
// volume. Moved must acknowledge durable takeover before dependent writes.
// Finish runs once even on a failed move and reports the disk outcome, not
// an index commit. Keep recoverable state on any ambiguous outcome.
type ReceiveHandoff struct {
	Destination string
	Moved       func() error
	Finish      func(moved bool, outcome error) error
}

// ErrSplitReceiveBatch requests ordinary per-file handoffs. Legal only
// before persisting any intent or attempting any move.
var ErrSplitReceiveBatch = errors.New("split receive delete batch")

// ReceiveBatchPolicy optionally groups independent regular deletions. The
// owner persists the intents before calling move, synchronously in order,
// and returns only after all successful moves are recoverable. A batch
// error rejects every index update. Never retain move or the input slice.
type ReceiveBatchPolicy interface {
	DeleteBatch(changes []ReceiveChange, move func(int, string) error) error
}

type receiveBinding struct {
	batchPolicy ReceiveBatchPolicy
	policy      ReceivePolicy
	err         error
}

func (m *model) bindReceive(cfg config.FolderConfiguration) receiveBinding {
	if m.bindReceiveFolder == nil || cfg.Paused || cfg.Type != config.FolderTypeReceiveOnly {
		return receiveBinding{}
	}
	filesystem := cfg.Filesystem()
	policy, err := m.bindReceiveFolder(cfg.ID, filesystem.URI())
	if err == nil && policy != nil && filesystem.Type() != fs.FilesystemTypeBasic {
		err = errors.ErrUnsupported
	}
	if err != nil {
		return receiveBinding{err: fmt.Errorf("binding receive folder: %w", err)}
	}
	batch, _ := policy.(ReceiveBatchPolicy)
	return receiveBinding{policy: policy, batchPolicy: batch}
}

func (f *sendReceiveFolder) beginHandoff(change ReceiveChange, scanChan chan<- string) (*ReceiveHandoff, error) {
	name := change.Current.Name
	if err := osutil.TraversesSymlink(f.mtimefs, filepath.Dir(name)); err != nil {
		return nil, err
	}
	before, err := fs.SnapshotMoveSource(f.mtimefs, name)
	if err != nil {
		return nil, err
	}
	return f.prepareHandoff(change, before, scanChan)
}

func (f *sendReceiveFolder) prepareHandoff(change ReceiveChange, before fs.FileInfo, scanChan chan<- string) (*ReceiveHandoff, error) {
	h, err := f.policy.Prepare(change)
	if err != nil {
		return nil, fmt.Errorf("preparing receive handoff: %w", err)
	}
	if h.Finish == nil {
		return nil, errors.New("incomplete receive handoff")
	}
	if h.Moved == nil || h.Destination == "" {
		err := errors.New("incomplete receive handoff")
		return nil, errors.Join(err, h.Finish(false, err))
	}

	// Preparing the intent can block. Check the actual source again before
	// touching its parent permissions or moving it out of the sync root.
	err = f.moveHandoff(change, before, h.Destination, scanChan)
	if err != nil {
		return nil, errors.Join(err, h.Finish(false, err))
	}
	if err := h.Moved(); err != nil {
		return nil, h.finish(err)
	}
	return &h, nil
}

func (f *sendReceiveFolder) moveHandoff(change ReceiveChange, before fs.FileInfo, destination string, scanChan chan<- string) error {
	name := change.Current.Name
	err := osutil.TraversesSymlink(f.mtimefs, filepath.Dir(name))
	if err == nil {
		err = f.inWritableDir(func(path string) error {
			stat, err := f.mtimefs.Lstat(path)
			if err != nil {
				return err
			}
			if err := f.scanIfItemChanged(path, stat, change.Current, true, change.Action != ReceiveReplace, scanChan); err != nil {
				return err
			}
			return fs.MoveToExclusive(f.mtimefs, path, destination, before)
		}, name)
	}

	return err
}

type deleteBatch struct {
	changes []ReceiveChange
	before  []fs.FileInfo
}

func (f *sendReceiveFolder) flushDeletes(ctx context.Context, b *deleteBatch, updates chan<- dbUpdateJob, scan chan<- string) {
	if b == nil || len(b.changes) == 0 {
		return
	}
	results := make([]error, len(b.changes))
	next := 0
	err := ctx.Err()
	if err == nil {
		err = f.batchPolicy.DeleteBatch(b.changes, func(j int, destination string) error {
			if j != next || j >= len(results) {
				return errors.New("unexpected receive batch index")
			}
			next++
			results[j] = ctx.Err()
			if results[j] == nil {
				results[j] = f.moveHandoff(b.changes[j], b.before[j], destination, scan)
			}
			return results[j]
		})
	}
	if errors.Is(err, ErrSplitReceiveBatch) && next == 0 {
		for j, c := range b.changes {
			result := ctx.Err()
			if result == nil {
				var h *ReceiveHandoff
				h, result = f.prepareHandoff(c, b.before[j], scan)
				result = h.finish(result)
			}
			results[j] = result
		}
		next = len(results)
		err = nil
	}
	if err == nil && next != len(results) {
		err = errors.New("incomplete receive batch")
	}
	for j, c := range b.changes {
		result := errors.Join(err, results[j])
		if result == nil {
			updates <- dbUpdateJob{file: c.Target, jobType: dbUpdateDeleteFile}
		}
		f.finishDelete(c.Target, result)
	}
	b.changes = b.changes[:0]
	b.before = b.before[:0]
}

func (h *ReceiveHandoff) finish(outcome error) error {
	if h == nil {
		return outcome
	}
	return errors.Join(outcome, h.Finish(true, outcome))
}

func (f *sendReceiveFolder) allowReceive(name string) bool {
	if f.policy != nil {
		if err := f.policy.Check(name); err != nil {
			f.newPullError(name, err)
			return false
		}
	}
	return true
}
