// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

//go:build linux || darwin

package main

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	native "github.com/syncthing/syncthing/lib/protocol"
	"github.com/syncthing/syncthing/lib/relay/protocol"
)

func TestManagedPolicyCommitErrorFencesExecution(t *testing.T) {
	execution := executionTestOwner(t)
	active := executionTestTransfer(t, execution, 1)
	pending := executionTestAdmission(execution, 2)
	if err := execution.install(t.Context(), pending); err != nil {
		t.Fatal(err)
	}

	// Use two connections to the same file as in production. A deferred
	// constraint makes the control writes succeed and fails only at COMMIT.
	control, err := sql.Open("sqlite", execution.path+"?_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	control.SetMaxOpenConns(1)
	_, err = control.Exec(`CREATE TABLE allowed_revision(revision INTEGER PRIMARY KEY);
		INSERT INTO allowed_revision VALUES(1);
		CREATE TABLE operations(id TEXT PRIMARY KEY, digest BLOB, revision INTEGER);
		CREATE TABLE node_meta(revision INTEGER REFERENCES allowed_revision(revision) DEFERRABLE INITIALLY DEFERRED, input BLOB);
		INSERT INTO node_meta VALUES(1,NULL)`)
	if err != nil {
		t.Fatal(err)
	}

	sender, receiver := net.Pipe()
	defer sender.Close()
	defer receiver.Close()
	s := &session{stop: make(chan struct{}), conns: []net.Conn{sender}, transfer: active}
	m := &managedRelay{
		config: managedConfig{Node: execution.node, Deployment: "deploy", Generation: "gen"},
		owner: &privateRelay{boot: execution.instance, audience: "device", issuer: "issuer",
			allocations: map[string]*privateAllocation{active.grant.ID: {session: s}}},
		db: control, execution: execution, active: true, revision: 1,
	}
	p := managedPolicy{Node: execution.node, Kind: "native", Mode: "stopped", Period: execution.period,
		Deployment: m.config.Deployment, Generation: m.config.Generation, Budget: executionMiB}
	p.Native.Device, p.Native.Issuer, p.Native.KeyID = m.owner.audience, m.owner.issuer, "key"
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	q := managedRequest{Operation: "stop", Nonce: "nonce", Expected: 1, Revision: 2, Instance: execution.instance,
		Policy: raw, Keys: map[string][]byte{"key": make([]byte, ed25519.PublicKeySize)},
		Binding: &managedBinding{Instance: execution.instance, Boot: execution.instance, Generation: p.Generation,
			Deployment: p.Deployment, Revision: 2, Digest: executionDigest(raw), Period: p.Period, Approved: p.Budget, Grant: p.Budget}}

	// Hold the socket result after delivery so its ledger settles after the fence.
	delayed := &executionDelayedTCPConn{Conn: sender, entered: make(chan struct{}), release: make(chan struct{})}
	finish := sync.OnceFunc(func() { close(delayed.release) })
	done := make(chan struct{})
	var written int
	var writeErr error
	go func() {
		defer close(done)
		written, writeErr = active.Write(native.NewDeviceID([]byte("source")), delayed, []byte("ok"), s.stop)
	}()
	defer func() { finish(); sender.Close(); <-done }()
	if err := receiver.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var received [2]byte
	if _, err := io.ReadFull(receiver, received[:]); err != nil || string(received[:]) != "ok" {
		t.Fatal("original socket output", received, err)
	}
	<-delayed.entered
	if err := m.apply(context.Background(), q); err == nil || !m.uncertain {
		t.Fatalf("policy commit did not enter the uncertain state: %v", err)
	}
	if m.active || m.revision != 1 {
		t.Errorf("uncertain policy: active=%t revision=%d", m.active, m.revision)
	}
	select {
	case <-s.stop:
	default:
		t.Error("session still running after uncertain policy commit")
	}
	permit := protocol.Permit{ID: pending.Credential, Purpose: pending.Purpose, Subject: pending.Native, Target: pending.NativeTarget, ExpiresAt: pending.ExpiresAt}
	if _, err := execution.Start(permit, "2"); !errors.Is(err, errExecutionSealed) {
		t.Errorf("old permit: got %v, want execution sealed", err)
	}
	if _, err := execution.acquire(nil, 1, "test-transfer"); !errors.Is(err, errExecutionSealed) {
		t.Errorf("new credit: got %v, want execution sealed", err)
	}
	finish()
	<-done
	if writeErr != nil || written != len(received) {
		t.Fatalf("settling delivered output: wrote %d, error %v", written, writeErr)
	}
	_, meters, err := execution.meters("", 0)
	if err != nil || len(meters) != 1 || meters[0].Written != uint64(len(received)) || execution.pending != 0 {
		t.Fatalf("meter after fence: %+v pending=%d error=%v", meters, execution.pending, err)
	}
}
