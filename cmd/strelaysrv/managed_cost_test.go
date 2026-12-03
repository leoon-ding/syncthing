// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	native "github.com/syncthing/syncthing/lib/protocol"
	"github.com/syncthing/syncthing/lib/relay/protocol"
)

func TestManagedExecutionCommitDeadlineRetainsOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := executionTestOwner(t)
		tx, err := m.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(`UPDATE execution_meta SET id=id`); err != nil {
			t.Fatal(err)
		}
		release := make(chan struct{})
		committed := make(chan error, 1)
		m.mu.Lock()
		started := time.Now()
		err = m.observeCommit(func() error {
			<-release
			err := tx.Commit()
			committed <- err
			return err
		}, nil)
		m.rollback(tx)
		m.mu.Unlock()
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) != time.Second || !m.failed {
			t.Fatalf("unbounded or unsealed commit: %v %v", err, time.Since(started))
		}
		if err := m.Close(); err == nil {
			t.Fatal("closed database while commit still owns it")
		}
		if _, err := m.acquire(make(chan struct{}), 1, "test-transfer"); err == nil {
			t.Fatal("unknown commit granted new output credit")
		}
		m.mu.Lock()
		if err := m.observeCommit(func() error { t.Error("second commit executed"); return nil }, nil); err == nil {
			t.Error("unknown commit allowed another transaction")
		}
		m.mu.Unlock()
		close(release)
		if err := <-committed; err != nil {
			t.Fatalf("timeout rolled back the original transaction: %v", err)
		}
		<-m.commitPending.done
		if ready, _, _, _, _ := m.status(); ready {
			t.Fatal("late commit success reopened consumption")
		}
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestManagedTransferQueuesPhysicalCloseDuringUnknownCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := executionTestOwner(t)
		x := executionTestTransfer(t, m, 1)
		tx, err := m.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		release := make(chan struct{})
		m.mu.Lock()
		err = m.observeCommit(func() error { <-release; return tx.Commit() }, nil)
		worker := m.commitPending
		m.mu.Unlock()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		for range 2 {
			if x.Close() == nil || x.closed {
				t.Fatal("session retired while the commit was unresolved")
			}
		}
		if len(worker.releases) != 1 || m.Close() == nil {
			t.Fatal("unresolved close was duplicated or lost")
		}
		close(release)
		<-worker.done
		if ready, _, _, _, _ := m.status(); ready {
			t.Fatal("report reopened the sealed node")
		}
		var active, retired, seq int
		if err = m.db.QueryRow(`SELECT active,retired,sequence FROM execution_admissions WHERE id=?`, x.grant.ID).Scan(&active, &retired, &seq); err != nil || active != 0 || retired != 1 {
			t.Fatal("physical session retirement", active, retired, err)
		}
		if err = x.Close(); err != nil {
			t.Fatal(err)
		}
		var after int
		if err = m.db.QueryRow(`SELECT sequence FROM execution_admissions WHERE id=?`, x.grant.ID).Scan(&after); err != nil || after != seq {
			t.Fatal("duplicate retirement", after, seq, err)
		}
	})
}

func TestManagedExecutionLateSettlementKeepsOtherOutputAndSeal(t *testing.T) {
	for _, clockRollback := range []bool{false, true} {
		for _, lateError := range []error{nil, errors.New("commit failed")} {
			synctest.Test(t, func(t *testing.T) {
				m := &managedExecution{pending: 2, changed: make(chan struct{}), periodNow: time.Now}
				if clockRollback {
					m.lastWall = time.Now().Unix() + 1
					m.live()
				}
				release := make(chan struct{})
				err := m.observeCommit(func() error { <-release; return lateError }, func() { m.pending--; m.completed += 1024 })
				if !errors.Is(err, context.DeadlineExceeded) || !m.failed || m.pending != 2 || m.completed != 0 {
					t.Fatalf("unknown outcome: %v", err)
				}
				physicalCloses := 0
				m.commitPending.releases = append(m.commitPending.releases, func() error { physicalCloses++; return nil })
				if err = m.drainCommit(); err == nil || physicalCloses != 0 {
					t.Fatal("physical retirement before completion")
				}
				close(release)
				<-m.commitPending.done
				for range 2 {
					err = m.drainCommit()
					if !m.failed {
						t.Fatal("completed transaction restored node admission")
					}
					if lateError != nil {
						if !errors.Is(err, lateError) || m.pending != 2 || m.completed != 0 || physicalCloses != 0 {
							t.Fatal("failed transaction retired local debt", err)
						}
					} else if err != nil || m.pending != 1 || m.completed != 1024 || physicalCloses != 1 {
						t.Fatal("successful settlement was lost or applied twice", err)
					}
					if m.Close() == nil {
						t.Fatal("closed database with an independent output outstanding")
					}
				}
			})
		}
	}
}

func executionTestOwner(t *testing.T) *managedExecution {
	t.Helper()
	path := filepath.Join(t.TempDir(), "node.sqlite")
	return executionTestOwnerAt(t, path, 32<<20)
}

func executionTestOwnerAt(t *testing.T, path string, budget uint64) *managedExecution {
	t.Helper()
	m := openExecutionTestOwner(t, path, budget)
	t.Cleanup(func() {
		m.seal()
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	return m
}

func openExecutionTestOwner(t *testing.T, path string, budget uint64) *managedExecution {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("PRAGMA user_version=1"); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	m, err := openManagedExecution(path, "node", "first")
	if err != nil {
		t.Fatal(err)
	}
	if err = m.configure(managedPolicy{Period: "period", Start: time.Now().Add(-time.Minute).Unix(), End: time.Now().Add(time.Hour).Unix(), Bandwidth: 16 << 20, Capacity: 256, Mode: "enabled"}, managedBinding{Revision: 1, Grant: budget}, true); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestManagedExecutionCancelOnlyConfirmedUnissuedReservation(t *testing.T) {
	for _, outcome := range []string{"confirmed", "commit result unknown", "wrong period", "metadata mismatch"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := openExecutionTestOwner(t, filepath.Join(t.TempDir(), "node.sqlite"), 8*executionMiB)
				defer m.db.Close()
				issued, err := m.acquire(make(chan struct{}), 1024, "test-transfer")
				if err != nil {
					t.Fatal(err)
				}
				tx, err := m.db.Begin()
				if err != nil {
					t.Fatal(err)
				}
				var b executionBlock
				b.period, b.reserved = m.period, executionMiB
				if err := tx.QueryRow(`INSERT INTO execution_blocks(instance,period,reserved) VALUES(?,?,?) RETURNING id`, m.instance, b.period, b.reserved).Scan(&b.id); err != nil {
					t.Fatal(err)
				}
				if _, err := tx.Exec(`UPDATE execution_meta SET blocks=blocks+1`); err != nil {
					t.Fatal(err)
				}
				if outcome == "wrong period" {
					b.period = "other"
				}
				if outcome == "metadata mismatch" {
					if _, err := tx.Exec(`UPDATE execution_meta SET blocks=1`); err != nil {
						t.Fatal(err)
					}
				}
				release := make(chan struct{})
				m.mu.Lock()
				err = m.commitReservation(func() error {
					<-release
					err := tx.Commit()
					if outcome == "commit result unknown" {
						return errors.Join(err, errors.New("lost commit result"))
					}
					return err
				}, b)
				worker := m.commitPending
				m.mu.Unlock()
				if !errors.Is(err, context.DeadlineExceeded) || worker == nil || m.Close() == nil {
					t.Fatal("lost unresolved reservation", err)
				}
				if ticket, err := m.acquire(make(chan struct{}), 1, "test-transfer"); ticket != nil || err == nil {
					t.Fatal("issued credit after deadline", ticket, err)
				}
				close(release)
				<-worker.done
				for range 2 {
					m.mu.Lock()
					err = m.drainCommit()
					m.mu.Unlock()
					if (err == nil) != (outcome == "confirmed") || !m.failed || m.pending != 1 || m.completed != 0 {
						t.Fatal("incorrect cancellation, debt or seal", outcome, err, m.pending, m.completed)
					}
				}
				var blocks, meta, kept, spent int
				if err = m.db.QueryRow(`SELECT (SELECT count(*) FROM execution_blocks),blocks,(SELECT count(*) FROM execution_blocks WHERE id=? AND instance=? AND period=? AND reserved=?),(SELECT sum(spent) FROM execution_budgets) FROM execution_meta`, issued.id, m.instance, issued.period, issued.reserved).Scan(&blocks, &meta, &kept, &spent); err != nil {
					t.Fatal(err)
				}
				want := 2
				if outcome == "confirmed" {
					want = 1
				}
				if blocks != want || kept != 1 || spent != 0 || outcome != "metadata mismatch" && meta != want || outcome == "metadata mismatch" && meta != 1 {
					t.Fatal("wrong durable blocks", blocks, meta, kept, spent)
				}
				if outcome == "metadata mismatch" {
					return
				}
				// Simulate losing this process with the other issued block still outstanding.
				if err := m.db.Close(); err != nil {
					t.Fatal(err)
				}
				next, err := openManagedExecution(m.path, m.node, "next")
				if err != nil {
					t.Fatal(err)
				}
				defer next.Close()
				_, records, err := next.meters(m.instance, 0)
				if err != nil || len(records) != want {
					t.Fatal("historical records", records, err)
				}
				for _, r := range records {
					if r.Unknown != executionMiB || r.Written != 0 {
						t.Fatal(r)
					}
				}
			})
		})
	}
}

func executionTestAdmission(m *managedExecution, id int) managedAdmission {
	return managedAdmission{Schema: 1, ID: fmt.Sprintf("admission-%d", id), Command: uint64(id), Node: m.node, Instance: m.instance, Assignment: fmt.Sprintf("allocation-%d", id), Kind: "native", Purpose: "connect", Subject: strings.Repeat("a", 64), Target: strings.Repeat("b", 64), Credential: fmt.Sprintf("credential-%d", id), TokenDigest: executionDigest([]byte(fmt.Sprint(id))), Slots: 1, ExpiresAt: time.Now().Add(20 * time.Second).Unix(), Native: native.NewDeviceID([]byte("source")).String(), NativeTarget: native.NewDeviceID([]byte("target")).String()}
}

func executionTestTransfer(t *testing.T, m *managedExecution, id int) *managedTransfer {
	t.Helper()
	return executionStartTestAdmission(t, m, id, executionTestAdmission(m, id))
}

func executionStartTestAdmission(t *testing.T, m *managedExecution, id int, a managedAdmission) *managedTransfer {
	t.Helper()
	if err := m.install(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	x, err := m.Start(protocol.Permit{ID: a.Credential, Purpose: a.Purpose, Subject: a.Native, Target: a.NativeTarget, ExpiresAt: a.ExpiresAt}, protocol.PermitToken(fmt.Sprint(id)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := x.Close(); err != nil {
			t.Error(err)
		}
	})
	return x.(*managedTransfer)
}

func TestManagedExecutionDrainAllowsExistingControlRenewalOnly(t *testing.T) {
	m := executionTestOwner(t)
	a := managedAdmission{Schema: 1, ID: "join-first", Node: m.node, Instance: m.instance, Assignment: "join-first", Kind: "native", Purpose: "join", Subject: strings.Repeat("a", 64), Credential: "first-credential", TokenDigest: executionDigest([]byte("first")), Slots: 1, ExpiresAt: time.Now().Add(200 * time.Second).Unix(), Native: native.NewDeviceID([]byte("registered")).String()}
	permit := func(a managedAdmission) protocol.Permit {
		return protocol.Permit{ID: a.Credential, Purpose: a.Purpose, Subject: a.Native, ExpiresAt: a.ExpiresAt}
	}
	if err := m.install(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if err := m.Join(permit(a), "first", false); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.admit = false
	m.mu.Unlock()
	b := a
	b.ID = "join-renewal"
	b.Assignment = b.ID
	b.Credential = "renew-credential"
	b.TokenDigest = executionDigest([]byte("renew"))
	b.RenewOnly = true
	if err := m.install(context.Background(), b); err != nil {
		t.Fatal("existing registration renewal", err)
	}
	if err := m.Join(permit(b), "renew", false); err == nil {
		t.Fatal("renew-only token created a new control connection")
	}
	if err := m.Join(permit(b), "renew", true); err != nil {
		t.Fatal("existing control could not renew", err)
	}
	c := b
	c.ID = "join-other"
	c.Assignment = c.ID
	c.Native = native.NewDeviceID([]byte("other")).String()
	if err := m.install(context.Background(), c); err == nil {
		t.Fatal("renew-only admission for an unregistered identity")
	}
	id, _ := native.DeviceIDFromString(a.Native)
	m.Leave(id)
	c = b
	c.ID = "join-after-close"
	c.Assignment = c.ID
	if err := m.install(context.Background(), c); err == nil {
		t.Fatal("closed registration renewed during drain")
	}
}

func TestManagedExecutionPolicyCapacity(t *testing.T) {
	m := executionTestOwner(t)
	first := executionTestTransfer(t, m, 1)
	second := executionTestAdmission(m, 2)
	if err := m.install(context.Background(), second); err != nil {
		t.Fatal(err)
	}
	p := managedPolicy{Period: m.period, Start: m.start, End: m.end, Bandwidth: m.bandwidth, Capacity: 1, Mode: "enabled"}
	b := managedBinding{Revision: 2, Grant: 32 * executionMiB}
	if err := m.configure(p, b, true); err != nil {
		t.Fatal(err)
	}
	third := executionTestAdmission(m, 3)
	if err := m.install(context.Background(), third); !errors.Is(err, errExecutionSealed) {
		t.Fatal("installed above reduced capacity", err)
	}
	if err := m.install(context.Background(), second); err != nil {
		t.Fatal("lost previously installed reservation", err)
	}
	permit := protocol.Permit{ID: second.Credential, Purpose: second.Purpose, Subject: second.Native, Target: second.NativeTarget, ExpiresAt: second.ExpiresAt}
	if x, err := m.Start(permit, "2"); x != nil || !errors.Is(err, errExecutionSealed) {
		t.Fatal("old reservation exceeded active capacity", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := m.install(context.Background(), third); !errors.Is(err, errExecutionSealed) {
		t.Fatal("ignored remaining reservation", err)
	}
	x, err := m.Start(permit, "2")
	if err != nil {
		t.Fatal("remaining reservation failed at available capacity", err)
	}
	if err := x.Close(); err != nil {
		t.Fatal(err)
	}
	if err := m.install(context.Background(), third); err != nil {
		t.Fatal("retired reservations still occupied capacity", err)
	}
	for _, limit := range []int{0, 257} {
		p.Capacity = limit
		if err := m.configure(p, b, true); !errors.Is(err, errExecutionSealed) {
			t.Fatal("invalid capacity accepted", limit, err)
		}
	}
}

func TestManagedExecutionMigrateUnackedBytes(t *testing.T) {
	m := executionTestOwner(t)
	// Seed an acknowledged record retained for 24h and a newer pending record.
	x := executionTestTransfer(t, m, 1)
	for i := range 2 {
		if err := x.settle(nil, "native_forward", x.grant.Subject, 9, 0); err != nil {
			t.Fatal(err)
		}
		if _, page, err := m.meters(m.instance, uint64(i)); err != nil || len(page) != 1 || page[0].Sequence != uint64(i+1) {
			t.Fatal(page, err)
		}
	}
	if err := x.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.db.Exec(`ALTER TABLE execution_meta DROP COLUMN unacked_bytes; PRAGMA user_version=3`); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := openManagedExecution(m.path, m.node, "successor")
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	var want int
	if err := next.db.QueryRow(`SELECT length(body)+128 FROM execution_records WHERE instance=? AND seq=2`, m.instance).Scan(&want); err != nil {
		t.Fatal(err)
	}
	check := func(want int) {
		t.Helper()
		var got int
		if err := next.db.QueryRow(`SELECT unacked_bytes FROM execution_meta`).Scan(&got); err != nil || got != want {
			t.Fatal("unacknowledged bytes", got, want, err)
		}
	}
	check(want)
	if _, _, err = next.meters(m.instance, 3); err == nil {
		t.Fatal("accepted ACK beyond issued")
	}
	check(want)
	if _, _, err = next.meters(m.instance, 1); err != nil {
		t.Fatal(err)
	}
	check(want)
	for _, ack := range []uint64{2, 2, 1} {
		if _, _, err = next.meters(m.instance, ack); err != nil {
			t.Fatal(err)
		}
		check(0)
	}
	var retained int
	if err := next.db.QueryRow(`SELECT count(*) FROM execution_records`).Scan(&retained); err != nil || retained != 2 {
		t.Fatal("ACK removed recent records", retained, err)
	}
}

func TestManagedExecutionStorageWatermarks(t *testing.T) {
	m := executionTestOwner(t)
	for _, percent := range []int{80, 90} {
		threshold := 256 * executionMiB * int64(percent) / 100
		for _, size := range []int64{threshold - 1, threshold} {
			if _, err := m.db.Exec(`UPDATE execution_meta SET unacked_bytes=?`, size); err != nil {
				t.Fatal(err)
			}
			if ok := m.storage(percent); ok != (size < threshold) {
				t.Fatal("storage watermark", percent, size, ok)
			}
		}
	}
}

func TestManagedExecutionBudgetDecreaseAndPeriodTail(t *testing.T) {
	m := executionTestOwner(t)
	x := executionTestTransfer(t, m, 1)
	clock := time.Now()
	m.periodNow = func() time.Time { return clock }
	old := managedPolicy{Period: m.period, Start: m.start, End: m.end, Bandwidth: m.bandwidth, Capacity: m.capacity, Mode: "enabled"}
	b, err := m.acquire(make(chan struct{}), 16, "test-transfer")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.configure(old, managedBinding{Revision: 2, Grant: 128}, true); err != nil {
		t.Fatal(err)
	}
	_, remaining, deficit, _, _ := m.status()
	if remaining != 0 || deficit != executionMiB-128 {
		t.Fatal("reserved credit erased by decrease", remaining, deficit)
	}
	if err := x.settle(b, "native_forward", x.grant.Subject, 256, 256); err != nil {
		t.Fatal(err)
	}
	_, remaining, deficit, _, _ = m.status()
	if remaining != 0 || deficit != 128 {
		t.Fatal("spent deficit missing", remaining, deficit)
	}
	if _, err = m.acquire(make(chan struct{}), 1, "test-transfer"); err == nil {
		t.Fatal("deficit granted new credit")
	}
	if err = m.configure(old, managedBinding{Revision: 2, Grant: 256}, true); err == nil {
		t.Fatal("same revision changed ceiling")
	}
	if err = m.configure(old, managedBinding{Revision: 3, Grant: 2 * executionMiB}, true); err != nil {
		t.Fatal(err)
	}
	b, err = m.acquire(make(chan struct{}), 16, "test-transfer")
	if err != nil {
		t.Fatal(err)
	}
	next := old
	next.Period, next.Start, next.End = "next", old.End, old.End+3600
	if err = m.configure(next, managedBinding{Revision: 4, Grant: executionMiB}, false); err == nil {
		t.Fatal("early rollover")
	}
	clock = time.Unix(next.Start, 0)
	if err = m.configure(next, managedBinding{Revision: 4, Grant: executionMiB}, true); err == nil {
		t.Fatal("unsettled old output crossed period")
	}
	if err = x.settle(b, "native_forward", x.grant.Subject, 16, 16); err != nil {
		t.Fatal(err)
	}
	if err = m.configure(next, managedBinding{Revision: 4, Grant: executionMiB}, true); err != nil {
		t.Fatal(err)
	}
	var spent uint64
	if err = m.db.QueryRow(`SELECT spent FROM execution_budgets WHERE period=?`, old.Period).Scan(&spent); err != nil || spent != 272 {
		t.Fatal("old tail attribution", spent, err)
	}
	if err = m.db.QueryRow(`SELECT spent FROM execution_budgets WHERE period=?`, next.Period).Scan(&spent); err != nil || spent != 0 {
		t.Fatal("old tail leaked into new period", spent, err)
	}
	_, remaining, deficit, _, _ = m.status()
	if remaining != executionMiB || deficit != 0 {
		t.Fatal("new period ceiling", remaining, deficit)
	}
	if err = m.configure(old, managedBinding{Revision: 5, Grant: 2 * executionMiB}, false); err == nil {
		t.Fatal("old period revived")
	}
}

type executionPartialConn struct {
	net.Conn
	n        int
	err      error
	deadline time.Time
}

func (c *executionPartialConn) Write(p []byte) (int, error)        { return min(c.n, len(p)), c.err }
func (c *executionPartialConn) SetWriteDeadline(d time.Time) error { c.deadline = d; return nil }

func TestManagedExecutionPartialWriteAndImmutableSnapshot(t *testing.T) {
	m := executionTestOwner(t)
	x := executionTestTransfer(t, m, 1)
	source, _ := native.DeviceIDFromString(x.grant.Native)
	target, _ := native.DeviceIDFromString(x.grant.NativeTarget)
	conn := &executionPartialConn{n: 3, err: io.ErrUnexpectedEOF}
	if n, err := x.Write(source, conn, []byte("payload"), make(chan struct{})); n != 3 || !errors.Is(err, io.ErrUnexpectedEOF) || conn.deadline.IsZero() {
		t.Fatal(n, err)
	}
	instance, first, err := m.meters("", 0)
	if err != nil || instance != m.instance || len(first) != 1 || first[0].Read != 7 || first[0].Written != 3 || first[0].Failed != 4 || first[0].Subject != x.grant.Subject {
		t.Fatal(first, err)
	}
	for i := 0; i < 16; i++ {
		if _, err := x.Write(source, &executionPartialConn{n: 7}, []byte("payload"), make(chan struct{})); err != nil {
			t.Fatal(err)
		}
	}
	_, replay, err := m.meters("", 0)
	a, _ := json.Marshal(first)
	b, _ := json.Marshal(replay)
	if err != nil || string(a) != string(b) {
		t.Fatal("offered body changed", err)
	}
	_, next, err := m.meters("", first[0].Sequence)
	if err != nil || len(next) != 1 || next[0].Written != 115 || next[0].Read != 119 {
		t.Fatal(next, err)
	}
	if _, err = x.Write(target, &executionPartialConn{n: 7}, []byte("payload"), make(chan struct{})); err != nil {
		t.Fatal(err)
	}
	_, reverse, err := m.meters("", next[0].Sequence)
	if err != nil || len(reverse) != 1 || reverse[0].Subject != x.grant.Target || reverse[0].Direction != "native_reverse" {
		t.Fatal(reverse, err)
	}
	var spent, blocks int
	if err = m.db.QueryRow(`SELECT spent FROM execution_budgets`).Scan(&spent); err != nil || spent != 122 {
		t.Fatal(spent, err)
	}
	if err = m.db.QueryRow(`SELECT count(*) FROM execution_blocks`).Scan(&blocks); err != nil || blocks != 0 {
		t.Fatal(blocks, err)
	}
	if _, _, err = m.meters("", reverse[0].Sequence+1); err == nil {
		t.Fatal("future ACK accepted")
	}
}

func TestManagedExecutionCrashTailAndHistoricalACK(t *testing.T) {
	m := executionTestOwner(t)
	stop := make(chan struct{})
	for i := 0; i < 2; i++ {
		if _, err := m.acquire(stop, 16384, "test-transfer"); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Close(); err == nil {
		t.Fatal("pending output teardown accepted")
	}
	// Simulate process death without the orderly close path. No refund occurs.
	if err := m.db.Close(); err != nil {
		t.Fatal(err)
	}
	m.pending = 0
	next, err := openManagedExecution(m.path, m.node, "successor")
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	instance, records, err := next.meters("", 0)
	if err != nil || instance != "first" || len(records) != 2 {
		t.Fatal(instance, records, err)
	}
	for _, r := range records {
		if r.Direction != "unknown" || r.Unknown != executionMiB || r.Written != 0 || r.Subject != "" {
			t.Fatal(r)
		}
	}
	var spent int
	if err = next.db.QueryRow(`SELECT spent FROM execution_budgets WHERE instance='first'`).Scan(&spent); err != nil || spent != 2*executionMiB {
		t.Fatal(spent, err)
	}
	instance, records, err = next.meters("first", 2)
	if err != nil || instance != "successor" || len(records) != 0 {
		t.Fatal(instance, records, err)
	}
	var retained int
	if err = next.db.QueryRow(`SELECT count(*) FROM execution_records`).Scan(&retained); err != nil || retained != 2 {
		t.Fatal(retained, err)
	}
	if _, err = next.db.Exec(`UPDATE execution_records SET acked_at=?`, time.Now().Add(-25*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, _, err = next.meters("first", 2); err != nil {
		t.Fatal(err)
	}
	if err = next.db.QueryRow(`SELECT count(*) FROM execution_records`).Scan(&retained); err != nil || retained != 0 {
		t.Fatal(retained, err)
	}
	if _, _, err = next.meters("first", 1); err != nil {
		t.Fatal("old ACK restored archived bytes", err)
	}
}

// This wrapper stops after the real socket write, before Write can report its
// result to the execution owner. Only the test process is killed; production
// code has no fault switch or substituted transaction implementation.
type executionCrashConn struct{ net.Conn }

func (c executionCrashConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err != nil || n != len(p) {
		return n, err
	}
	select {}
}

func executionWriteDuplex(t *testing.T, x *managedTransfer, destinations [2]net.Conn, volume int) {
	t.Helper()
	const chunk = 16384
	stop := make(chan struct{})
	devices := [2]native.DeviceID{native.NewDeviceID([]byte("source")), native.NewDeviceID([]byte("target"))}
	payloads := [2][]byte{bytes.Repeat([]byte{0x5a}, chunk), bytes.Repeat([]byte{0xa5}, chunk)}
	for i := 0; i < volume/chunk; i++ {
		for side, device := range devices {
			if n, err := x.Write(device, destinations[side], payloads[side], stop); err != nil || n != chunk {
				t.Fatal("normal output", side, n, err)
			}
		}
	}
}

// Check the recipient as well as the byte count in each direction. A shared
// sink could accept both payloads even if the reverse path never carried data.
func executionReadDuplex(receivers [2]net.Conn, volume int, deadline time.Time) error {
	const chunk = 16384
	payloads := [2][]byte{bytes.Repeat([]byte{0x5a}, chunk), bytes.Repeat([]byte{0xa5}, chunk)}
	for _, receiver := range receivers {
		if err := receiver.SetReadDeadline(deadline); err != nil {
			return err
		}
	}
	buffer := make([]byte, chunk)
	for i := 0; i < volume/chunk; i++ {
		for side, receiver := range receivers {
			if _, err := io.ReadFull(receiver, buffer); err != nil {
				return fmt.Errorf("direction %d frame %d: %w", side, i, err)
			}
			if !bytes.Equal(buffer, payloads[side]) {
				return fmt.Errorf("direction %d frame %d: wrong payload", side, i)
			}
		}
	}
	return nil
}

type executionPartialTCPConn struct{ net.Conn }

func (c executionPartialTCPConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p[:13])
	return n, errors.Join(err, io.ErrUnexpectedEOF)
}

type executionDelayedTCPConn struct {
	net.Conn
	deadline         time.Time
	entered, release chan struct{}
}

func (c *executionDelayedTCPConn) SetWriteDeadline(d time.Time) error {
	c.deadline = d
	return c.Conn.SetWriteDeadline(d)
}

func (c *executionDelayedTCPConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	close(c.entered)
	<-c.release
	return n, err
}

func TestManagedExecutionClockFenceSettlesOriginalTCPOutput(t *testing.T) {
	for _, tc := range []struct {
		name    string
		step    time.Duration
		written int
	}{
		{"forward", 143 * time.Millisecond, 1024},
		{"rollback", -143 * time.Millisecond, 1024},
		{"rollback-partial", -143 * time.Millisecond, 13},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := executionTestOwner(t)
			x := executionTestTransfer(t, m, 1)
			clock := time.Now().Add(time.Second).Truncate(time.Second).Add(40 * time.Millisecond)
			m.periodNow = func() time.Time { return clock }
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			sender, err := net.DialTimeout("tcp", listener.Addr().String(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer sender.Close()
			receiver, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer receiver.Close()
			source := native.NewDeviceID([]byte("source"))
			stop := make(chan struct{})
			// Emit a baseline checkpoint so the next cumulative timestamp must stay monotonic.
			if n, err := x.Write(source, sender, []byte{7}, stop); n != 1 || err != nil {
				t.Fatal(n, err)
			}
			if err := receiver.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			var first [1]byte
			if _, err := io.ReadFull(receiver, first[:]); err != nil || first[0] != 7 {
				t.Fatal(first, err)
			}
			_, previous, err := m.meters("", 0)
			if err != nil || len(previous) != 1 || previous[0].Written != 1 {
				t.Fatal(previous, err)
			}
			payload := bytes.Repeat([]byte{0xa9}, 1024)
			var destination net.Conn = sender
			var wantErr error
			if tc.written < len(payload) {
				destination = executionPartialTCPConn{sender}
				wantErr = io.ErrUnexpectedEOF
			}
			delayed := &executionDelayedTCPConn{Conn: destination, entered: make(chan struct{}), release: make(chan struct{})}
			release := sync.OnceFunc(func() { close(delayed.release) })
			finished := make(chan struct{})
			var written int
			var writeErr error
			go func() {
				defer close(finished)
				written, writeErr = x.Write(source, delayed, payload, stop)
			}()
			defer func() {
				release()
				<-finished
			}()
			select {
			case <-delayed.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("socket write did not complete")
			}
			got := make([]byte, tc.written)
			if _, err := io.ReadFull(receiver, got); err != nil || !bytes.Equal(got, payload[:tc.written]) {
				t.Fatal("physical output", err)
			}
			m.mu.Lock()
			clock = clock.Add(tc.step)
			m.mu.Unlock()
			ready, _, _, _, _ := m.status()
			if ready != (tc.step > 0) {
				t.Fatal("readiness", ready)
			}
			release()
			<-finished
			if written != tc.written || !errors.Is(writeErr, wantErr) || errors.Is(writeErr, errExecutionSealed) {
				t.Fatal("settlement", written, writeErr)
			}
			if tc.step < 0 {
				clock = clock.Add(time.Minute)
				if n, err := x.Write(source, sender, payload, stop); n != 0 || !errors.Is(err, errExecutionSealed) {
					t.Fatal("new output after rollback", n, err)
				}
				if _, err := m.rate(x.grant.ID, 1, time.Now().Add(time.Second), stop); !errors.Is(err, errExecutionSealed) {
					t.Fatal("submitted fresh bytes under an earlier reservation", err)
				}
				p := managedPolicy{Period: m.period, Start: m.start, End: m.end, Bandwidth: m.bandwidth, Capacity: m.capacity, Mode: "enabled"}
				if err := m.configure(p, managedBinding{Revision: 2, Grant: 32 << 20}, true); !errors.Is(err, errExecutionSealed) {
					t.Fatal("reactivated", err)
				}
			}
			for i := 0; i < 2; i++ {
				if err := x.Close(); err != nil {
					t.Fatal(err)
				}
			}
			var pending, spent, active int
			var raw []byte
			if err := m.db.QueryRow(`SELECT
 (SELECT count(*) FROM execution_blocks),
 (SELECT spent FROM execution_budgets WHERE instance=? AND period=?),
 (SELECT active FROM execution_admissions WHERE id=?), body
 FROM execution_totals WHERE resource=? AND direction='native_forward'`, m.instance, m.period, x.grant.ID, x.grant.ID).Scan(&pending, &spent, &active, &raw); err != nil {
				t.Fatal(err)
			}
			var meter managedMeter
			if err := json.Unmarshal(raw, &meter); err != nil {
				t.Fatal(err)
			}
			if active != 0 || pending != 0 || spent != 1+tc.written || meter.Period != m.period || meter.Read != 1025 || meter.Written != uint64(spent) || meter.Failed != uint64(1024-tc.written) || meter.Observed < previous[0].Observed {
				t.Fatal("original account", active, pending, spent, meter)
			}
			if err := m.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := openManagedExecution(m.path, m.node, "second")
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			for range 2 {
				_, history, err := reopened.meters(m.instance, previous[0].Sequence)
				if err != nil || len(history) != 1 || history[0].Period != meter.Period || history[0].Written != meter.Written || history[0].Failed != meter.Failed || history[0].Observed != meter.Observed {
					t.Fatal("historical report after restart", history, err)
				}
			}
			t.Logf("step=%s received=%d spent=%d (including baseline byte) pending=%d active=%d ready=%t", tc.step, tc.written, spent, pending, active, ready)
		})
	}
}

// Each case first verifies 64 MiB in each direction on real TCP sockets. The
// fault changes only the completion boundary or stored history; production
// output/credit/settlement code and its normal rate limits stay unchanged.
func TestManagedExecution64MiBFaults(t *testing.T) {
	if testing.Short() {
		t.Skip("64 MiB per direction; runs in the managed relay volume CI step")
	}
	for _, scenario := range []string{"partial-write", "late-period-tail", "corrupt-history"} {
		t.Run(scenario, func(t *testing.T) {
			const volume, chunk = 64 << 20, 16384
			m := executionTestOwnerAt(t, filepath.Join(t.TempDir(), "node.sqlite"), 256<<20)
			x := executionTestTransfer(t, m, 1)
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			conn, err := net.DialTimeout("tcp", listener.Addr().String(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			listener.(*net.TCPListener).SetDeadline(time.Now().Add(time.Second))
			received, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer received.Close()
			// The instrumented SQLite owner can run below the rate ceiling.
			// This reader bounds only test cleanup; each production output still
			// has its unchanged two-second write deadline.
			readDone := make(chan error, 1)
			go func() {
				readDone <- executionReadDuplex([2]net.Conn{received, conn}, volume, time.Now().Add(5*time.Minute))
			}()
			readerJoined := false
			defer func() {
				if !readerJoined {
					received.Close()
					conn.Close()
					if err := <-readDone; err != nil {
						t.Log("TCP probe reader", err)
					}
				}
			}()
			executionWriteDuplex(t, x, [2]net.Conn{conn, received}, volume)
			err = <-readDone
			readerJoined = true
			if err != nil {
				t.Fatal(err)
			}
			_, baseline, err := m.meters("", 0)
			if err != nil || len(baseline) != 2 || baseline[0].Written != volume || baseline[1].Written != volume {
				t.Fatal("baseline meters", baseline, err)
			}
			source := native.NewDeviceID([]byte("source"))
			payload := bytes.Repeat([]byte{0x5a}, chunk)
			switch scenario {
			case "partial-write":
				n, err := x.Write(source, executionPartialTCPConn{conn}, payload, make(chan struct{}))
				if n != 13 || !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatal("partial completion", n, err)
				}
				actual := make([]byte, n)
				if _, err := io.ReadFull(received, actual); err != nil || !bytes.Equal(actual, payload[:n]) {
					t.Fatal("actual partial output", err)
				}
				_, records, err := m.meters("", baseline[len(baseline)-1].Sequence)
				if err != nil || len(records) != 1 || records[0].Read != volume+chunk || records[0].Written != volume+13 || records[0].Failed != chunk-13 {
					t.Fatal("partial accounting", records, err)
				}
			case "late-period-tail":
				clock := time.Now()
				m.periodNow = func() time.Time { return clock }
				delayed := &executionDelayedTCPConn{Conn: conn, entered: make(chan struct{}), release: make(chan struct{})}
				var release sync.Once
				done := make(chan error, 1)
				joined := false
				defer func() {
					release.Do(func() { close(delayed.release) })
					if !joined {
						<-done
					}
				}()
				go func() {
					n, err := x.Write(source, delayed, payload, make(chan struct{}))
					if err == nil && n != chunk {
						err = io.ErrShortWrite
					}
					done <- err
				}()
				select {
				case <-delayed.entered:
				case <-time.After(3 * time.Second):
					t.Fatal("tail never reached TCP")
				}
				actual := make([]byte, chunk)
				if _, err := io.ReadFull(received, actual); err != nil || !bytes.Equal(actual, payload) {
					t.Fatal("tail output", err)
				}
				timer := time.NewTimer(time.Until(delayed.deadline))
				<-timer.C // Completion is deliberately withheld beyond the output deadline.
				oldPeriod := m.period
				next := managedPolicy{Period: "next", Start: m.end, End: m.end + 3600, Bandwidth: m.bandwidth, Capacity: m.capacity, Mode: "enabled"}
				clock = time.Unix(next.Start, 0)
				if err := m.configure(next, managedBinding{Revision: 2, Grant: executionMiB}, true); err == nil {
					t.Fatal("pending old output entered next period")
				}
				if err := m.Close(); err == nil {
					t.Fatal("destroyed late output dependency")
				}
				release.Do(func() { close(delayed.release) })
				err = <-done
				joined = true
				if err != nil {
					t.Fatal("late settlement", err)
				}
				if err := m.configure(next, managedBinding{Revision: 2, Grant: executionMiB}, true); err != nil {
					t.Fatal(err)
				}
				var oldSpent, newSpent uint64
				if err := m.db.QueryRow(`SELECT spent FROM execution_budgets WHERE period=?`, oldPeriod).Scan(&oldSpent); err != nil {
					t.Fatal(err)
				}
				if err := m.db.QueryRow(`SELECT spent FROM execution_budgets WHERE period=?`, next.Period).Scan(&newSpent); err != nil || oldSpent != 2*volume+chunk || newSpent != 0 {
					t.Fatal("late period accounting", oldSpent, newSpent, err)
				}
			case "corrupt-history":
				if err := x.Close(); err != nil {
					t.Fatal(err)
				}
				if _, err := m.db.Exec(`UPDATE execution_totals SET body='{}'`); err != nil {
					t.Fatal(err)
				}
				if err := m.Close(); err != nil {
					t.Fatal(err)
				}
				next, err := openManagedExecution(m.path, m.node, "successor")
				if next != nil {
					next.Close()
				}
				if err == nil {
					t.Fatal("corrupt history restored spending authority")
				}
			}
			t.Logf("%s after verified %d actual duplex TCP bytes", scenario, 2*volume)
		})
	}
}

func TestManagedExecutionProcessCrashTail(t *testing.T) {
	if testing.Short() {
		t.Skip("64 MiB per direction; runs in the managed relay volume CI step")
	}
	const volume, chunk = 64 << 20, 16384
	if path := os.Getenv("LIBSCM_NATIVE_CRASH_DB"); path != "" {
		m := executionTestOwnerAt(t, path, 256<<20)
		x := executionTestTransfer(t, m, 1)
		var destinations [2]net.Conn
		for side := range destinations {
			conn, err := net.DialTimeout("tcp", os.Getenv("LIBSCM_NATIVE_CRASH_ADDR"), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			destinations[side] = conn
		}
		stop := make(chan struct{})
		source := native.NewDeviceID([]byte("source"))
		target := native.NewDeviceID([]byte("target"))
		executionWriteDuplex(t, x, destinations, volume)
		// Publish but deliberately lose the ACK before the crash.
		if _, _, err := m.meters("", 0); err != nil {
			t.Fatal(err)
		}
		tails := [2][]byte{bytes.Repeat([]byte{0x5a}, chunk), bytes.Repeat([]byte{0xa5}, chunk)}
		for side, device := range [2]native.DeviceID{source, target} {
			go func() {
				_, _ = x.Write(device, executionCrashConn{destinations[side]}, tails[side], stop)
			}()
		}
		select {}
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	path := filepath.Join(t.TempDir(), "node.sqlite")
	child := exec.Command(os.Args[0], "-test.run=^TestManagedExecutionProcessCrashTail$", "-test.timeout=6m")
	child.Env = append(os.Environ(), "LIBSCM_NATIVE_CRASH_DB="+path, "LIBSCM_NATIVE_CRASH_ADDR="+listener.Addr().String())
	child.Stdout = os.Stdout
	child.Stderr = os.Stderr
	if err = child.Start(); err != nil {
		t.Fatal(err)
	}
	joined := false
	defer func() {
		if !joined {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	}()
	listener.(*net.TCPListener).SetDeadline(time.Now().Add(10 * time.Second))
	var receivers [2]net.Conn
	for side := range receivers {
		conn, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		receivers[side] = conn
	}
	// The initial 128 MiB verifies content before injecting the crash. Give
	// that setup the same bound as the other instrumented 64 MiB/direction
	// cases, then bound the two actual fault writes independently.
	if err := executionReadDuplex(receivers, volume, time.Now().Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := executionReadDuplex(receivers, chunk, time.Now().Add(5*time.Second)); err != nil {
		t.Fatal("unsettled tail", err)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err == nil {
		t.Fatal("child exited normally instead of crashing")
	}
	joined = true
	next, err := openManagedExecution(path, "node", "successor")
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	_, records, err := next.meters("", 0)
	if err != nil {
		t.Fatal(err)
	}
	var written, unknown, sequence uint64
	for _, r := range records {
		written += r.Written
		unknown += r.Unknown
		sequence = max(sequence, r.Sequence)
	}
	if written != 2*volume || unknown != 2*executionMiB {
		t.Fatal("crash lost confirmed output or refunded unfinished credit", written, unknown)
	}
	_, replay, err := next.meters("", 0)
	a, _ := json.Marshal(records)
	b, _ := json.Marshal(replay)
	if err != nil || !bytes.Equal(a, b) {
		t.Fatal("lost ACK replay changed historical meters", err)
	}
	for i := 0; i < 2; i++ {
		if _, _, err := next.meters("first", sequence); err != nil {
			t.Fatal("replayed ACK failed", err)
		}
	}
	var spent uint64
	if err := next.db.QueryRow(`SELECT spent FROM execution_budgets WHERE instance='first'`).Scan(&spent); err != nil || spent != written+unknown {
		t.Fatal("ACK changed durable expenditure", spent, err)
	}
	t.Logf("actual duplex output=%d; crash tail=%d actual bytes covered by %d unknown bytes; replay/ACK stable", written, 2*chunk, unknown)
}

func TestManagedExecutionCanceledOutputRetainsAndDrains(t *testing.T) {
	m := executionTestOwner(t)
	x := executionTestTransfer(t, m, 1)
	source, _ := native.DeviceIDFromString(x.grant.Native)
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	done := make(chan error, 1)
	go func() { _, err := x.Write(source, a, make([]byte, 16384), make(chan struct{})); done <- err }()
	m.mu.Lock()
	change := m.changed
	m.mu.Unlock()
	// Wait for the durable reservation, then seal. Teardown must retain the DB
	// while the socket owner still holds the ticket.
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	for {
		m.mu.Lock()
		pending := m.pending
		change = m.changed
		m.mu.Unlock()
		if pending != 0 {
			break
		}
		select {
		case <-change:
		case <-deadline.C:
			t.Fatal("no output credit")
		}
	}
	m.seal()
	if err := m.Close(); err == nil {
		t.Fatal("closed output dependency early")
	}
	a.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("closed write succeeded")
		}
	case <-deadline.C:
		t.Fatal("output failed to drain")
	}
	_, records, err := m.meters("", 0)
	if err != nil || len(records) != 1 || records[0].Written != 0 || records[0].Failed != 16384 {
		t.Fatal(records, err)
	}
}

type executionObservedConn struct {
	net.Conn
	entered chan struct{}
}

func (c *executionObservedConn) Write(b []byte) (int, error) {
	close(c.entered)
	return c.Conn.Write(b)
}

func TestManagedExecutionTwoSlowOneHealthy(t *testing.T) {
	m := executionTestOwner(t)
	const attempts = 3
	done := make(chan error, 2)
	var sockets []net.Conn
	running := 0
	defer func() {
		for _, conn := range sockets {
			conn.Close()
		}
		for ; running > 0; running-- {
			<-done
		}
	}()
	for i := 1; i <= 2; i++ {
		x := executionTestTransfer(t, m, i)
		source, _ := native.DeviceIDFromString(x.grant.Native)
		a, b := net.Pipe()
		sockets = append(sockets, a, b)
		conn := &executionObservedConn{Conn: a, entered: make(chan struct{})}
		running++
		go func() {
			var err error
			for attempt := 0; attempt < attempts; attempt++ {
				var destination net.Conn = a
				if attempt == 0 {
					destination = conn
				}
				// A slow flow immediately competes for another credit after its
				// deadline. An already waiting healthy flow must retain FIFO order.
				_, err = x.Write(source, destination, make([]byte, 16384), make(chan struct{}))
				if err == nil {
					break
				}
			}
			done <- err
		}()
		select {
		case <-conn.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("slow writer did not reach the actual socket")
		}
	}
	m.mu.Lock()
	pending := m.pending
	m.mu.Unlock()
	if pending != 2 {
		t.Fatal("slow writers did not hold both credits", pending)
	}
	x := executionTestTransfer(t, m, 3)
	source, _ := native.DeviceIDFromString(x.grant.Native)
	started := time.Now()
	n, err := x.Write(source, &executionPartialConn{n: 16384}, make([]byte, 16384), make(chan struct{}))
	if err != nil || n != 16384 || time.Since(started) > 5*time.Second {
		t.Fatal("healthy output starved behind two slow sockets", n, err, time.Since(started))
	}
	for i := 0; i < 2; i++ {
		if err := <-done; err == nil {
			t.Error("slow socket ignored its absolute output deadline")
		}
		running--
	}
	var blocks int
	if err := m.db.QueryRow(`SELECT count(*) FROM execution_blocks`).Scan(&blocks); err != nil || blocks != 0 {
		t.Fatal("completed outputs retained credit", blocks, err)
	}
	_, records, err := m.meters("", 0)
	var read, written, failed uint64
	for _, r := range records {
		read += r.Read
		written += r.Written
		failed += r.Failed
	}
	if err != nil || read != (2*attempts+1)*16384 || written != 16384 || failed != 2*attempts*16384 {
		t.Fatal("slow/healthy output accounting", read, written, failed, err)
	}
}

func TestManagedExecutionRejectsCorruption(t *testing.T) {
	for _, statement := range []string{`UPDATE execution_meta SET unacked_bytes=0`, `UPDATE execution_budgets SET spent=0`, `DELETE FROM execution_budgets`, `UPDATE execution_records SET body='{}'`, `UPDATE execution_totals SET body='{}'`} {
		t.Run(statement, func(t *testing.T) {
			m := executionTestOwner(t)
			x := executionTestTransfer(t, m, 1)
			source, _ := native.DeviceIDFromString(x.grant.Native)
			if _, err := x.Write(source, &executionPartialConn{n: 7}, []byte("payload"), make(chan struct{})); err != nil {
				t.Fatal(err)
			}
			if _, _, err := m.meters("", 0); err != nil {
				t.Fatal(err)
			}
			if err := x.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := m.db.Exec(statement); err != nil {
				t.Fatal(err)
			}
			if err := m.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := openManagedExecution(m.path, m.node, "successor")
			if reopened != nil {
				reopened.Close()
			}
			if err == nil {
				t.Fatal("corrupt ledger reopened")
			}
		})
	}
}

func TestManagedExecutionWriteSize(t *testing.T) {
	for _, tc := range []struct {
		rate        uint64
		limit, want int
	}{
		{1, executionMaxFrame, 1},
		{20000, executionMaxFrame, 5000},
		{^uint64(0), executionMaxFrame + 1, executionMaxFrame},
		{^uint64(0), 7, 7},
		{^uint64(0), 0, 0},
	} {
		if got := executionWriteSize(tc.rate, tc.limit); got != tc.want {
			t.Errorf("rate %d limit %d: got %d, want %d", tc.rate, tc.limit, got, tc.want)
		}
	}
}

func TestManagedExecutionLowBandwidth(t *testing.T) {
	m := executionTestOwner(t)
	p := managedPolicy{Period: m.period, Start: m.start, End: m.end, Bandwidth: 20000, Capacity: 2, Mode: "enabled"}
	b := managedBinding{Revision: 2, Grant: 32 * executionMiB}
	if err := m.configure(p, b, true); err == nil {
		t.Fatal("low node rate accepted without explicit policy")
	}
	p.LowRate = true
	if err := m.configure(p, b, true); err != nil {
		t.Fatal(err)
	}
	if n, err := m.rate("transfer-a", 16384, time.Now().Add(2*time.Second), make(chan struct{})); err != nil || n != 5000 {
		t.Fatal("unexpected low-rate ticket", n, err)
	}
}

func TestManagedExecutionLowRateCancelAfterPartialFrame(t *testing.T) {
	m := executionTestOwner(t)
	x := executionTestTransfer(t, m, 1)
	p := managedPolicy{Period: m.period, Start: m.start, End: m.end, Bandwidth: 4096, LowRate: true, Capacity: 2, Mode: "enabled"}
	if err := m.configure(p, managedBinding{Revision: 2, Grant: 32 * executionMiB}, true); err != nil {
		t.Fatal(err)
	}
	source, _ := native.DeviceIDFromString(x.grant.Native)
	sender, receiver := net.Pipe()
	defer sender.Close()
	defer receiver.Close()
	stop := make(chan struct{})
	entered := make(chan struct{})
	result := make(chan error, 1)
	var written int
	go func() {
		var err error
		written, err = x.Write(source, &executionObservedConn{Conn: sender, entered: entered}, make([]byte, 16384), stop)
		result <- err
	}()
	select {
	case <-entered:
	case err := <-result:
		t.Fatal("no low-rate output", err)
	case <-time.After(3 * time.Second):
		t.Fatal("no first chunk")
	}
	close(stop)
	buf := make([]byte, 16384)
	n, err := receiver.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if err = <-result; !errors.Is(err, context.Canceled) || n <= 0 || n >= len(buf) || n != written {
		t.Fatal("partial frame cancellation", n, written, err)
	}
	_, rows, err := m.meters("", 0)
	if err != nil || len(rows) != 1 || rows[0].Read != 16384 || rows[0].Written != uint64(n) || rows[0].Failed != uint64(16384-n) {
		t.Fatal("incorrect canceled frame ledger", rows, err)
	}
	var spent, blocks int
	if err = m.db.QueryRow("SELECT spent, (SELECT count(*) FROM execution_blocks) FROM execution_budgets").Scan(&spent, &blocks); err != nil || spent != n || blocks != 0 {
		t.Fatal("unsettled cancellation", spent, blocks, err)
	}
}

// At 4 KiB/s, 32 queued 1 KiB writes need eight seconds even with
// immediately writable sockets. They must keep their FIFO turns.
func TestManagedExecutionLowRateQueueProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := executionTestOwner(t)
		p := managedPolicy{Period: m.period, Start: m.start, End: m.end, Bandwidth: 4096, LowRate: true, Capacity: 32, Mode: "enabled"}
		if err := m.configure(p, managedBinding{Revision: 2, Grant: 32 * executionMiB}, true); err != nil {
			t.Fatal(err)
		}
		var transfers []*managedTransfer
		for i := 1; i <= 32; i++ {
			a := executionTestAdmission(m, i)
			source := []byte(fmt.Sprintf("source-%d", i))
			target := []byte(fmt.Sprintf("target-%d", i))
			a.Subject, a.Target = executionDigest(source), executionDigest(target)
			a.Native, a.NativeTarget = native.NewDeviceID(source).String(), native.NewDeviceID(target).String()
			transfers = append(transfers, executionStartTestAdmission(t, m, i, a))
		}
		start := make(chan struct{})
		results := make(chan error, len(transfers))
		for _, x := range transfers {
			source, err := native.DeviceIDFromString(x.grant.Native)
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				<-start
				n, err := x.Write(source, &executionPartialConn{n: 1024}, make([]byte, 1024), nil)
				if err == nil && n != 1024 {
					err = io.ErrShortWrite
				}
				results <- err
			}()
		}
		m.nodeBucket = executionBucket{at: time.Now()}
		close(start)
		for range cap(results) {
			if err := <-results; err != nil {
				t.Errorf("queued write: %v", err)
			}
		}
	})
}
