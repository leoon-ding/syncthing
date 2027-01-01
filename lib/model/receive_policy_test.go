// Copyright (C) 2027 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

//go:build darwin || linux || windows

package model

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/syncthing/syncthing/lib/config"
	"github.com/syncthing/syncthing/lib/events"
	"github.com/syncthing/syncthing/lib/fs"
	"github.com/syncthing/syncthing/lib/protocol"
)

type testReceivePolicy struct {
	prepare   func(ReceiveChange) (ReceiveHandoff, error)
	check     func(string) error
	committed chan protocol.FileInfo
}

func (p *testReceivePolicy) Check(name string) error {
	if p.check != nil {
		return p.check(name)
	}
	return nil
}

func (p *testReceivePolicy) Prepare(c ReceiveChange) (ReceiveHandoff, error) {
	return p.prepare(c)
}

func (p *testReceivePolicy) Committed(files []protocol.FileInfo) {
	if p.committed != nil {
		for _, file := range files {
			p.committed <- file
		}
	}
}

func testHandoff(dst string) ReceiveHandoff {
	return ReceiveHandoff{
		Destination: dst,
		Moved:       func() error { return nil },
		Finish:      func(bool, error) error { return nil },
	}
}

// Use the real receive-only runner, local SQLite index and basic filesystem.
// A configured trashcan also exercises the upgrade path.
func receiveModel(t *testing.T, bind ReceiveFolderBinder) (*testModel, *receiveOnlyFolder) {
	t.Helper()
	cfg := newFolderConfig()
	cfg.Type = config.FolderTypeReceiveOnly
	cfg.FilesystemType = config.FilesystemTypeBasic
	cfg.Path = t.TempDir()
	cfg.Versioning = config.VersioningConfiguration{Type: "trashcan", CleanupIntervalS: 3600}
	w, cancel := newConfigWrapper(defaultCfgWrapper.RawCopy())
	t.Cleanup(cancel)
	c := w.RawCopy()
	c.Folders = []config.FolderConfiguration{cfg}
	replace(t, w, c)
	m := newModel(t, w, myID, nil)
	m.bindReceiveFolder = bind
	m.ServeBackground()
	t.Cleanup(func() {
		m.cancel()
		<-m.stopped
		m.evCancel()
	})
	r, _ := m.folderRunners.Get(cfg.ID)
	f := r.(*receiveOnlyFolder)
	<-f.initialScanFinished
	return m, f
}

func requireBody(t *testing.T, path, want string) {
	t.Helper()
	b, err := os.ReadFile(path)
	must(t, err)
	if string(b) != want {
		t.Fatalf("got %q at %s, want %q", b, path, want)
	}
}

func TestReceivePolicyPull(t *testing.T) {
	dir := t.TempDir()
	receipts := make(chan ReceiveChange, 8)
	p := &testReceivePolicy{committed: make(chan protocol.FileInfo, 12)}
	p.prepare = func(c ReceiveChange) (ReceiveHandoff, error) {
		receipts <- c
		return testHandoff(filepath.Join(dir, fmt.Sprint(c.Target.Sequence))), nil
	}
	m, f := receiveModel(t, func(id, root string) (ReceivePolicy, error) {
		if id != "default" || !filepath.IsAbs(root) {
			return nil, errors.New("bad binding")
		}
		return p, nil
	})
	if f.versioner != nil || f.policy != p {
		t.Fatal("policy did not replace versioner")
	}
	fc := addFakeConn(m, device1, f.ID)
	sub := m.evLogger.Subscribe(events.FolderErrors)
	defer sub.Unsubscribe()
	var seq int64
	send := func(kind protocol.FileInfoType, body string, deleted bool) {
		t.Helper()
		seq++
		v := protocol.Vector{Counters: []protocol.Counter{{ID: device1.Short(), Value: uint64(seq)}}}
		fc.mut.Lock()
		fc.addFileLocked("x", 0o755, kind, []byte(body), v, 0)
		file := fc.files[len(fc.files)-1]
		fc.mut.Unlock()
		file.Sequence, file.ModifiedS, file.ModifiedBy = seq, 1700000000+seq, device1.Short()
		if deleted {
			file.Deleted, file.Blocks = true, nil
		}
		batch := []protocol.FileInfo{prepareFileInfoForIndex(file)}
		if seq == 1 {
			must(t, m.Index(fc, &protocol.Index{Folder: f.ID, Files: batch, LastSequence: seq}))
		} else {
			must(t, m.IndexUpdate(fc, &protocol.IndexUpdate{Folder: f.ID, Files: batch, PrevSequence: seq - 1, LastSequence: seq}))
		}
		select {
		case err := <-sub.C():
			t.Fatal(err.Data)
		case got := <-p.committed:
			index, ok := m.testCurrentFolderFile(f.ID, "x")
			if !ok || !got.Version.Equal(v) || !index.Version.Equal(v) || index.Deleted != deleted || index.Type != kind {
				t.Fatalf("incorrect commit for revision %d: %v / %v", seq, got, index)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("no commit at revision %d", seq)
		}
	}
	send(protocol.FileInfoTypeFile, "old", false)
	send(protocol.FileInfoTypeFile, "old", false) // metadata only
	send(protocol.FileInfoTypeFile, "A", false)
	requireBody(t, filepath.Join(f.Path, "x"), "A")
	if len(receipts) != 0 {
		t.Fatal("ordinary update was staged")
	}
	send(protocol.FileInfoTypeFile, "", true)
	send(protocol.FileInfoTypeFile, "B", false)
	// A file changed into a directory and was then deleted while offline.
	send(protocol.FileInfoTypeDirectory, "", true)
	send(protocol.FileInfoTypeDirectory, "", false)
	send(protocol.FileInfoTypeFile, "", true) // inverse skipped transition
	send(protocol.FileInfoTypeFile, "C", false)
	send(protocol.FileInfoTypeDirectory, "", false)
	if len(receipts) != 3 {
		t.Fatalf("got %d handoffs, want three", len(receipts))
	}
	for i, expected := range []struct {
		seq    int64
		body   string
		action ReceiveAction
	}{
		{4, "A", ReceiveDelete}, {6, "B", ReceiveDelete}, {10, "C", ReceiveReplace},
	} {
		change := <-receipts
		if change.Action != expected.action || change.Current.Name != "x" || change.Target.Sequence != expected.seq {
			t.Fatalf("handoff %d: %+v", i, change)
		}
		requireBody(t, filepath.Join(dir, fmt.Sprint(expected.seq)), expected.body)
	}
	if _, err := os.Lstat(filepath.Join(f.Path, ".stversions")); !os.IsNotExist(err) {
		t.Fatalf("legacy versions path: %v", err)
	}
}

func TestReceivePolicyBinding(t *testing.T) {
	denied := errors.New("denied")
	m, f := receiveModel(t, func(string, string) (ReceivePolicy, error) { return nil, denied })
	if !errors.Is(m.ScanFolder(f.ID), denied) || !errors.Is(f.doInSync(f.revert), denied) || f.versioner != nil {
		t.Fatal("denied folder is active")
	}
	cfg := f.FolderConfiguration
	cfg.Type = config.FolderTypeSendReceive
	if b := m.bindReceive(cfg); b.err != nil || b.policy != nil {
		t.Fatal("managed unrelated folder")
	}
	_, unmanaged := receiveModel(t, func(string, string) (ReceivePolicy, error) { return nil, nil })
	if unmanaged.versioner == nil || unmanaged.policy != nil {
		t.Fatal("unmanaged versioner missing")
	}
}

type blockedRenameFS struct{ fs.Filesystem }

func (blockedRenameFS) Rename(string, string) error { return os.ErrPermission }

func TestReceivePolicyReplacementFailure(t *testing.T) {
	t.Run("writable", func(t *testing.T) { testReplacementFailure(t, false) })
	t.Run("read-only", func(t *testing.T) { testReplacementFailure(t, true) })
}

func testReplacementFailure(t *testing.T, readOnly bool) {
	t.Helper()
	m, f := receiveModel(t, func(string, string) (ReceivePolicy, error) { return &testReceivePolicy{}, nil })
	writeFile(t, f.mtimefs, "x", []byte("old"))
	if readOnly {
		must(t, f.mtimefs.Chmod("x", 0o444))
	}
	must(t, m.ScanFolder(f.ID))
	m.cancel()
	<-m.stopped
	cur, ok := m.testCurrentFolderFile(f.ID, "x")
	if !ok {
		t.Fatal("missing current file")
	}
	target := cur
	target.Permissions |= 0o200
	target.Version = cur.Version.Update(device1.Short())
	tmp := fs.TempName("x")
	writeFile(t, f.mtimefs, tmp, []byte("new"))
	updates, scans := make(chan dbUpdateJob, 2), make(chan string, 2)
	original := f.mtimefs
	f.mtimefs = blockedRenameFS{original}
	err := f.performFinish(target, cur, true, tmp, updates, scans)
	if !errors.Is(err, os.ErrPermission) || len(updates) != 0 {
		t.Fatalf("failed replace: %v, jobs %d", err, len(updates))
	}
	requireBody(t, filepath.Join(f.Path, "x"), "old")
	requireBody(t, filepath.Join(f.Path, tmp), "new")
	if readOnly {
		info, err := original.Lstat("x")
		must(t, err)
		if info.Mode()&0o200 != 0 {
			t.Fatal("failed replacement left old file writable")
		}
	}
	f.mtimefs = original
	must(t, f.performFinish(target, cur, true, tmp, updates, scans))
	requireBody(t, filepath.Join(f.Path, "x"), "new")
	if len(updates) != 1 {
		t.Fatalf("queued %d updates", len(updates))
	}
}

type swappedTargetFS struct{ fs.Filesystem }

func (f swappedTargetFS) Rename(_, to string) error {
	if err := f.Filesystem.Rename(to, "previous"); err != nil {
		return err
	}
	if err := f.Filesystem.Rename("other", to); err != nil {
		return err
	}
	return os.ErrPermission
}

func TestReceivePolicyReplacementTargetChanged(t *testing.T) {
	filesystem := fs.NewFilesystem(fs.FilesystemTypeBasic, t.TempDir())
	writeFilePerm(t, filesystem, "x", []byte("old"), 0o444)
	writeFilePerm(t, filesystem, "other", []byte("other"), 0o644)
	err := replaceReadOnly(swappedTargetFS{filesystem}, "tmp", "x")
	if !errors.Is(err, os.ErrPermission) || !errors.Is(err, errModified) {
		t.Fatalf("replacement error: %v", err)
	}
	info, err := filesystem.Lstat("x")
	must(t, err)
	if info.Mode()&0o200 == 0 {
		t.Fatal("changed permissions of an unrelated replacement")
	}
}

func TestReceivePolicyHandoffFailures(t *testing.T) {
	for _, mode := range []string{"prepare", "collision", "changed", "moved", "finish"} {
		t.Run(mode, func(t *testing.T) {
			p := &testReceivePolicy{}
			m, f := receiveModel(t, func(string, string) (ReceivePolicy, error) { return p, nil })
			writeFile(t, f.mtimefs, "x", []byte("A"))
			must(t, m.ScanFolder(f.ID))
			m.cancel()
			<-m.stopped
			cur, ok := m.testCurrentFolderFile(f.ID, "x")
			if !ok {
				t.Fatal("missing current file")
			}
			del := cur
			del.SetDeleted(device1.Short())
			dst := filepath.Join(t.TempDir(), "item")
			path := filepath.Join(f.Path, "x")
			blocked, finished := false, false
			p.check = func(name string) error {
				if blocked {
					return os.ErrPermission
				}
				return nil
			}
			p.prepare = func(c ReceiveChange) (ReceiveHandoff, error) {
				if c.Action != ReceiveDelete || c.Current.Name != "x" || !c.Target.Deleted {
					t.Fatalf("wrong change %+v", c)
				}
				h := testHandoff(dst)
				switch mode {
				case "prepare":
					return ReceiveHandoff{}, context.DeadlineExceeded
				case "collision":
					must(t, os.WriteFile(dst, []byte("prior"), 0o600))
				case "changed":
					info, err := os.Stat(path)
					must(t, err)
					must(t, os.Rename(path, path+".saved"))
					must(t, os.WriteFile(path, []byte("B"), info.Mode().Perm()))
					must(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
				case "moved":
					h.Moved = func() error { blocked = true; return os.ErrNotExist }
				}
				h.Finish = func(moved bool, outcome error) error {
					if finished || moved != (mode == "moved" || mode == "finish") || (outcome == nil) != (mode == "finish") {
						t.Fatalf("moved=%v err=%v", moved, outcome)
					}
					finished = true
					if mode == "finish" {
						return os.ErrNotExist
					}
					return nil
				}
				return h, nil
			}
			f.tempPullErrors = make(map[string]string)
			updates, scans := make(chan dbUpdateJob, 2), make(chan string, 3)
			f.deleteFileWithCurrent(del, cur, true, updates, scans)
			if len(updates) != 0 || f.tempPullErrors["x"] == "" || finished != (mode != "prepare") {
				t.Fatalf("jobs=%d errors=%v finished=%v", len(updates), f.tempPullErrors, finished)
			}
			switch mode {
			case "moved", "finish":
				requireBody(t, dst, "A")
				if mode == "moved" && f.checkParent(filepath.Join("x", "child"), scans) {
					t.Fatal("recreated unacknowledged parent")
				}
			case "changed":
				requireBody(t, path, "B")
				requireBody(t, path+".saved", "A")
			default:
				requireBody(t, path, "A")
				if mode == "collision" {
					requireBody(t, dst, "prior")
				} else {
					p.prepare = func(ReceiveChange) (ReceiveHandoff, error) { return testHandoff(dst), nil }
					f.tempPullErrors = make(map[string]string)
					f.deleteFileWithCurrent(del, cur, true, updates, scans)
					if len(updates) != 1 || len(f.tempPullErrors) > 0 {
						t.Fatalf("retry: jobs=%d errors=%v", len(updates), f.tempPullErrors)
					}
					requireBody(t, dst, "A")
				}
			}
		})
	}
}

type testDeleteBatch struct {
	*testReceivePolicy
	run func([]ReceiveChange, func(int, string) error) error
}

func (p testDeleteBatch) DeleteBatch(changes []ReceiveChange, move func(int, string) error) error {
	return p.run(changes, move)
}

func TestReceivePolicyDeleteBatch(t *testing.T) {
	for _, mode := range []string{"partial", "cancel", "failed-sync", "missing-call", "split"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			updates, scans := make(chan dbUpdateJob, 2), make(chan string, 4)
			p := testDeleteBatch{testReceivePolicy: &testReceivePolicy{prepare: func(c ReceiveChange) (ReceiveHandoff, error) {
				return testHandoff(filepath.Join(dir, c.Current.Name)), nil
			}}}
			p.run = func(changes []ReceiveChange, move func(int, string) error) error {
				if mode == "split" {
					return ErrSplitReceiveBatch
				}
				if len(changes) != 2 {
					t.Fatal("unexpected batch")
				}
				for j, c := range changes {
					if c.Action != ReceiveDelete || c.Target.Name != c.Current.Name || !c.Target.Deleted {
						t.Fatal("wrong change")
					}
					if j == 1 {
						switch mode {
						case "cancel":
							cancel()
						case "missing-call":
							return nil
						case "partial":
							must(t, os.WriteFile(filepath.Join(dir, c.Current.Name), []byte("prior"), 0600))
						}
					}
					err := move(j, filepath.Join(dir, c.Current.Name))
					if (err != nil) != (j == 1 && mode != "failed-sync") {
						t.Fatalf("move %d: %v", j, err)
					}
					if len(updates) != 0 {
						t.Fatal("premature commit")
					}
				}
				if mode == "failed-sync" {
					return os.ErrNotExist
				}
				return nil
			}
			m, f := receiveModel(t, func(string, string) (ReceivePolicy, error) { return p, nil })
			for _, name := range []string{"a", "b"} {
				writeFile(t, f.mtimefs, name, []byte(name))
			}
			must(t, m.ScanFolder(f.ID))
			m.cancel()
			<-m.stopped
			batch := new(deleteBatch)
			f.tempPullErrors = make(map[string]string)
			for _, name := range []string{"a", "b"} {
				cur, ok := m.testCurrentFolderFile(f.ID, name)
				if !ok {
					t.Fatal("missing file")
				}
				del := cur
				del.SetDeleted(device1.Short())
				f.deleteFileOrQueue(del, cur, true, updates, scans, batch)
			}
			f.flushDeletes(ctx, batch, updates, scans)
			requireBody(t, filepath.Join(dir, "a"), "a")
			if mode == "split" {
				requireBody(t, filepath.Join(dir, "b"), "b")
				if len(updates) != 2 || len(f.tempPullErrors) > 0 {
					t.Fatal("split lost item")
				}
				return
			}
			if mode == "failed-sync" {
				requireBody(t, filepath.Join(dir, "b"), "b")
			} else {
				requireBody(t, filepath.Join(f.Path, "b"), "b")
			}
			if mode == "partial" {
				requireBody(t, filepath.Join(dir, "b"), "prior")
			}
			if mode == "partial" || mode == "cancel" {
				if len(updates) != 1 || (<-updates).file.Name != "a" || f.tempPullErrors["b"] == "" {
					t.Fatalf("bad partial: %v", f.tempPullErrors)
				}
			} else if len(updates) != 0 || len(f.tempPullErrors) != 2 {
				t.Fatalf("accepted unverified batch %v", f.tempPullErrors)
			}
		})
	}
}

func TestReceivePolicyRevert(t *testing.T) {
	dir := t.TempDir()
	denied := true
	committed := make(chan protocol.FileInfo, 8)
	p := &testReceivePolicy{committed: committed, prepare: func(c ReceiveChange) (ReceiveHandoff, error) {
		if c.Action != ReceiveRevert {
			return ReceiveHandoff{}, errors.New("wrong action")
		}
		if c.Current.Name == "b" && denied {
			return ReceiveHandoff{}, os.ErrPermission
		}
		return testHandoff(filepath.Join(dir, c.Current.Name)), nil
	}}
	m, f := receiveModel(t, func(string, string) (ReceivePolicy, error) { return p, nil })
	for _, name := range []string{"a", "b", "c"} {
		writeFile(t, f.mtimefs, name, []byte(name))
	}
	slot := filepath.Join(f.Path, ".stversions", "b")
	must(t, os.MkdirAll(filepath.Dir(slot), 0o700))
	must(t, os.WriteFile(slot, []byte("legacy"), 0o600))
	must(t, m.ScanFolder(f.ID))
	before := make(map[string]int64)
	for _, name := range []string{"a", "b", "c"} {
		fi, ok := m.testCurrentFolderFile(f.ID, name)
		if !ok {
			t.Fatal("missing local addition", name)
		}
		before[name] = fi.Sequence
	}
	checkCommitted := func(names ...string) {
		t.Helper()
		seen := make(map[string]bool)
		for len(committed) != 0 {
			fi := <-committed
			if !fi.Deleted || !fi.Version.IsEmpty() || fi.Sequence != before[fi.Name] || seen[fi.Name] {
				t.Fatalf("unexpected Revert commit: %v", fi)
			}
			seen[fi.Name] = true
		}
		if len(seen) != len(names) {
			t.Fatalf("Revert committed %v, want %v", seen, names)
		}
		for _, name := range names {
			if !seen[name] {
				t.Fatal("missing Revert commit", name)
			}
		}
	}
	if err := f.doInSync(f.revert); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("revert: %v", err)
	}
	checkCommitted("a", "c")
	for _, name := range []string{"a", "c"} {
		requireBody(t, filepath.Join(dir, name), name)
		if fi, ok := m.testCurrentFolderFile(f.ID, name); ok && !fi.Deleted {
			t.Fatal("uncommitted revert", name)
		}
	}
	requireBody(t, filepath.Join(f.Path, "b"), "b")
	denied = false
	must(t, f.doInSync(f.revert))
	checkCommitted("b")
	requireBody(t, filepath.Join(dir, "b"), "b")
	requireBody(t, slot, "legacy")
}

func TestReceivePolicyRename(t *testing.T) {
	for _, failure := range []bool{false, true} {
		t.Run(fmt.Sprintf("target-failure=%t", failure), func(t *testing.T) {
			p := &testReceivePolicy{}
			m, f := receiveModel(t, func(string, string) (ReceivePolicy, error) { return p, nil })
			writeFile(t, f.mtimefs, "from", []byte("data"))
			must(t, m.ScanFolder(f.ID))
			m.cancel()
			<-m.stopped
			cur, ok := m.testCurrentFolderFile(f.ID, "from")
			if !ok {
				t.Fatal("missing source")
			}
			deleted, target := cur, cur
			deleted.SetDeleted(device1.Short())
			target.Name = "to"
			target.Version = target.Version.Update(device1.Short())
			dst := filepath.Join(t.TempDir(), "saved")
			done := false
			p.prepare = func(c ReceiveChange) (ReceiveHandoff, error) {
				if c.Action != ReceiveRename || c.Current.Name != "from" || c.RenameTo.Name != "to" || !c.Target.Deleted {
					t.Fatalf("change: %+v", c)
				}
				h := testHandoff(dst)
				h.Moved = func() error {
					if failure {
						writeFile(t, f.mtimefs, "to", []byte("intervening"))
					}
					return nil
				}
				h.Finish = func(moved bool, err error) error {
					if !moved || (err != nil) != failure || done {
						t.Fatalf("move=%t err=%v", moved, err)
					}
					done = true
					return nil
				}
				return h, nil
			}
			updates, scans := make(chan dbUpdateJob, 3), make(chan string, 3)
			err := f.renameFile(cur, deleted, target, updates, scans)
			if !done || (err != nil) != failure {
				t.Fatalf("rename done=%t error=%v", done, err)
			}
			requireBody(t, dst, "data")
			if failure {
				if len(updates) != 0 || !errors.Is(err, errModified) {
					t.Fatalf("premature commit or wrong error: %v", err)
				}
				requireBody(t, filepath.Join(f.Path, "to"), "intervening")
				requireBody(t, filepath.Join(f.Path, fs.TempName("to")), "data")
			} else {
				if len(updates) != 2 {
					t.Fatalf("updates: %d", len(updates))
				}
				requireBody(t, filepath.Join(f.Path, "to"), "data")
			}
		})
	}
}

func TestReceivePolicyPendingTransition(t *testing.T) {
	p := &testReceivePolicy{}
	m, f := receiveModel(t, func(string, string) (ReceivePolicy, error) { return p, nil })
	writeFile(t, f.mtimefs, "x", []byte("old"))
	must(t, m.ScanFolder(f.ID))
	m.cancel()
	<-m.stopped
	f.tempPullErrors = make(map[string]string)
	dir, ok := m.testCurrentFolderFile(f.ID, "x")
	if !ok {
		t.Fatal("missing file")
	}
	dir.Type = protocol.FileInfoTypeDirectory
	dir.Version = dir.Version.Update(device1.Short())
	blocked := false
	dst := filepath.Join(t.TempDir(), "old")
	p.prepare = func(c ReceiveChange) (ReceiveHandoff, error) {
		if c.Action != ReceiveReplace || !c.Target.IsDirectory() {
			t.Fatalf("change: %+v", c)
		}
		h := testHandoff(dst)
		h.Moved = func() error { blocked = true; return os.ErrPermission }
		return h, nil
	}
	p.check = func(name string) error {
		if blocked && (name == "x" || name == filepath.Join("x", "child")) {
			return os.ErrPermission
		}
		return nil
	}
	updates, scans := make(chan dbUpdateJob, 3), make(chan string, 3)
	f.handleDir(dir, updates, scans)
	requireBody(t, dst, "old")
	if !blocked || len(updates) != 0 || f.checkParent(filepath.Join("x", "child"), scans) || !f.checkParent("unrelated", scans) {
		t.Fatal("wrong admission after failed takeover")
	}
	if _, err := os.Stat(filepath.Join(f.Path, "x")); !os.IsNotExist(err) {
		t.Fatalf("recreated parent: %v", err)
	}
	must(t, f.mtimefs.Mkdir("x", 0o700))
	if err := f.deleteDirOnDisk("x", scans); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("queued directory bypassed admission: %v", err)
	}
	blocked = false
	must(t, f.deleteDirOnDisk("x", scans))
	writeFile(t, f.mtimefs, "x", []byte("replacement"))
	if !errors.Is(f.deleteDirOnDisk("x", scans), errModified) {
		t.Fatal("removed new file as directory")
	}
	requireBody(t, filepath.Join(f.Path, "x"), "replacement")
}
